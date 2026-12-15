// Package config loads the harvester's runtime settings from the
// environment, and provides the shared YAML/JSON decoding used by the
// source and sink configuration files.
//
// Settings come from the environment only. An optional configs/.env file
// is read first for local development; real environment variables always
// win over it.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// State backend names accepted by STATE_BACKEND.
const (
	StateBolt  = "bolt"
	StateRedis = "redis"
	StateNone  = "none"
)

// Config is the harvester's runtime configuration.
type Config struct {
	// AppName and Env label the process in logs.
	AppName string
	Env     string
	// LogLevel is the minimum level written to stdout.
	LogLevel slog.Level

	// SourcesFile and SinksFile are paths to the YAML or JSON files
	// describing what to crawl and where to deliver.
	SourcesFile string
	SinksFile   string

	// CrawlInterval is how often each source is crawled by default.
	CrawlInterval time.Duration
	// SourceConcurrency bounds how many sources are crawled at once.
	SourceConcurrency int
	// IndexConcurrency bounds concurrent child sitemap fetches per index.
	IndexConcurrency int
	// ArticleConcurrency bounds in-flight metadata scrapes per source.
	ArticleConcurrency int
	// DeliveryConcurrency bounds in-flight sink deliveries per source.
	DeliveryConcurrency int
	// PerHostRPS caps requests per second to any single host.
	PerHostRPS float64

	// StateBackend selects the persistent state store: bolt, redis, or none.
	StateBackend string
	// StatePath is the bbolt database file when StateBackend is bolt.
	StatePath string
	// StateRedisURL addresses Redis when StateBackend is redis. It routinely
	// carries a password, so no error or log in this service ever quotes it.
	StateRedisURL string
	// StateTTL is how long delivered article IDs remain marked as seen.
	StateTTL time.Duration
	// StateCleanupInterval is how often expired Bolt entries are swept.
	StateCleanupInterval time.Duration

	// OutboxMaxAge bounds how long failed sink deliveries remain queued.
	OutboxMaxAge time.Duration
	// OutboxMaxAttempts caps delivery retries per outbox item.
	OutboxMaxAttempts int

	// FetchTimeout bounds one sitemap request.
	FetchTimeout time.Duration
	// ScrapeTimeout bounds one article metadata request.
	ScrapeTimeout time.Duration
	// ShutdownTimeout bounds graceful state and sink drain on exit.
	ShutdownTimeout time.Duration

	// AdminAddr is the listen address for /healthz, /readyz, and /metrics.
	// An empty value disables the admin HTTP server.
	AdminAddr string
}

// Load reads configuration from the environment and validates it.
func Load() (*Config, error) {
	// A missing .env is normal in production, so the error is ignored.
	_ = godotenv.Load("configs/.env")

	var errs []error
	get := func(fn func() error) {
		if err := fn(); err != nil {
			errs = append(errs, err)
		}
	}

	cfg := &Config{
		AppName:       env("APP_NAME", "samvad-news-harvester"),
		Env:           env("APP_ENV", "development"),
		SourcesFile:   envIfSetElseDefault("SOURCES_FILE", "./configs/sources.yaml"),
		SinksFile:     envIfSetElseDefault("SINKS_FILE", "./configs/sinks.yaml"),
		StateBackend:  strings.ToLower(env("STATE_BACKEND", StateBolt)),
		StatePath:     envIfSetElseDefault("STATE_PATH", "./data/state.db"),
		StateRedisURL: env("STATE_REDIS_URL", ""),
		AdminAddr:     envIfSetElseDefault("ADMIN_ADDR", "127.0.0.1:8080"),
	}

	get(func() (err error) { cfg.LogLevel, err = envLevel("LOG_LEVEL", slog.LevelInfo); return })
	get(func() (err error) { cfg.CrawlInterval, err = envDuration("CRAWL_INTERVAL", 15*time.Minute); return })
	get(func() (err error) { cfg.SourceConcurrency, err = envInt("SOURCE_CONCURRENCY", 8); return })
	get(func() (err error) { cfg.IndexConcurrency, err = envInt("INDEX_CONCURRENCY", 4); return })
	get(func() (err error) { cfg.ArticleConcurrency, err = envInt("ARTICLE_CONCURRENCY", 10); return })
	get(func() (err error) { cfg.DeliveryConcurrency, err = envInt("DELIVERY_CONCURRENCY", 8); return })
	get(func() (err error) { cfg.PerHostRPS, err = envFloat("PER_HOST_RPS", 2); return })
	get(func() (err error) { cfg.StateTTL, err = envDuration("STATE_TTL", 120*time.Hour); return })
	get(func() (err error) {
		cfg.StateCleanupInterval, err = envDuration("STATE_CLEANUP_INTERVAL", 12*time.Hour)
		return
	})
	get(func() (err error) { cfg.OutboxMaxAge, err = envDuration("OUTBOX_MAX_AGE", 24*time.Hour); return })
	get(func() (err error) { cfg.OutboxMaxAttempts, err = envInt("OUTBOX_MAX_ATTEMPTS", 10); return })
	get(func() (err error) { cfg.FetchTimeout, err = envDuration("FETCH_TIMEOUT", 30*time.Second); return })
	get(func() (err error) { cfg.ScrapeTimeout, err = envDuration("SCRAPE_TIMEOUT", 15*time.Second); return })
	get(func() (err error) { cfg.ShutdownTimeout, err = envDuration("SHUTDOWN_TIMEOUT", 10*time.Second); return })

	parseErr := errors.Join(errs...)
	// Validate runs even when parsing failed so operators see every problem in
	// one pass. Failed parses keep their valid default to avoid noise.
	if err := errors.Join(parseErr, cfg.Validate()); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Validate reports every problem with the configuration at once.
func (c *Config) Validate() error {
	var errs []error

	if c.SourcesFile == "" {
		errs = append(errs, errors.New("SOURCES_FILE must not be empty"))
	}
	if c.SinksFile == "" {
		errs = append(errs, errors.New("SINKS_FILE must not be empty"))
	}
	if c.CrawlInterval <= 0 {
		errs = append(errs, errors.New("CRAWL_INTERVAL must be positive"))
	}
	if c.SourceConcurrency < 1 {
		errs = append(errs, errors.New("SOURCE_CONCURRENCY must be at least 1"))
	}
	if c.IndexConcurrency < 1 {
		errs = append(errs, errors.New("INDEX_CONCURRENCY must be at least 1"))
	}
	if c.ArticleConcurrency < 1 {
		errs = append(errs, errors.New("ARTICLE_CONCURRENCY must be at least 1"))
	}
	if c.DeliveryConcurrency < 1 {
		errs = append(errs, errors.New("DELIVERY_CONCURRENCY must be at least 1"))
	}
	if c.PerHostRPS <= 0 {
		errs = append(errs, errors.New("PER_HOST_RPS must be positive"))
	}
	if c.FetchTimeout <= 0 {
		errs = append(errs, errors.New("FETCH_TIMEOUT must be positive"))
	}
	if c.ScrapeTimeout <= 0 {
		errs = append(errs, errors.New("SCRAPE_TIMEOUT must be positive"))
	}
	if c.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("SHUTDOWN_TIMEOUT must be positive"))
	}

	if err := validateAdminAddr(c.AdminAddr); err != nil {
		errs = append(errs, err)
	}

	errs = append(errs, validateState(c)...)

	return errors.Join(errs...)
}

func validateAdminAddr(addr string) error {
	if addr == "" {
		return nil
	}

	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("ADMIN_ADDR %q must be host:port or :port: %w", addr, err)
	}

	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("ADMIN_ADDR %q has invalid port %q", addr, portStr)
	}

	return nil
}

func validateState(c *Config) []error {
	var errs []error

	switch c.StateBackend {
	case StateNone:
		return nil
	case StateBolt:
		if strings.TrimSpace(c.StatePath) == "" {
			errs = append(errs, errors.New("STATE_PATH is required when STATE_BACKEND is bolt"))
		}
		if c.StateCleanupInterval <= 0 {
			errs = append(errs, errors.New("STATE_CLEANUP_INTERVAL must be positive"))
		}
	case StateRedis:
		if strings.TrimSpace(c.StateRedisURL) == "" {
			errs = append(errs, errors.New("STATE_REDIS_URL is required when STATE_BACKEND is redis"))
		}
	default:
		return []error{fmt.Errorf("STATE_BACKEND %q is not supported (use %q, %q or %q)",
			c.StateBackend, StateBolt, StateRedis, StateNone)}
	}

	if c.StateTTL <= 0 {
		errs = append(errs, errors.New("STATE_TTL must be positive"))
	}
	if c.OutboxMaxAge <= 0 {
		errs = append(errs, errors.New("OUTBOX_MAX_AGE must be positive"))
	}
	if c.OutboxMaxAttempts < 1 {
		errs = append(errs, errors.New("OUTBOX_MAX_ATTEMPTS must be at least 1"))
	}

	return errs
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIfSetElseDefault(key, defaultVal string) string {
	v, ok := os.LookupEnv(key)
	if !ok {
		return defaultVal
	}
	return strings.TrimSpace(v)
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		return fallback, fmt.Errorf("%s: %q is not a duration such as 15m or 90s", key, raw)
	}

	return d, nil
}

func envInt(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}

	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback, fmt.Errorf("%s: %q is not an integer", key, raw)
	}

	return n, nil
}

func envFloat(key string, fallback float64) (float64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}

	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback, fmt.Errorf("%s: %q is not a number", key, raw)
	}

	return f, nil
}

func envLevel(key string, fallback slog.Level) (slog.Level, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "":
		return fallback, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return fallback, fmt.Errorf("%s: %q is not a level (use debug, info, warn or error)", key, raw)
	}
}
