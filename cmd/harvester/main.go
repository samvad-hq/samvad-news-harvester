// Command harvester crawls news sitemaps and delivers article events to
// the configured sinks.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/config"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/enrich"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/harvest"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/httpx"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/telemetry"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

const (
	// maxArticleBodyBytes caps each article page download while streaming only <head>.
	maxArticleBodyBytes    int64 = 512 << 10
	hostLimiterSweepPeriod       = 15 * time.Minute
	hostLimiterIdleTTL           = time.Hour
)

type managedState interface {
	harvest.StateStore
	telemetry.ReadyChecker
}

func main() {
	validateOnly := flag.Bool("validate", false, "check the configuration and exit without crawling")
	once := flag.Bool("once", false, "run a single crawl and exit")
	showVersion := flag.Bool("version", false, "print the build version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(buildVersion())
		return
	}

	if err := run(*validateOnly, *once); err != nil {
		fmt.Fprintf(os.Stderr, "harvester: %v\n", err)
		os.Exit(1)
	}
}

func run(validateOnly, once bool) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return execute(ctx, cfg, validateOnly, once, log)
}

func execute(
	ctx context.Context,
	cfg *config.Config,
	validateOnly bool,
	once bool,
	log *slog.Logger,
	httpOpts ...httpx.Option,
) error {
	sources, err := source.LoadFile(cfg.SourcesFile)
	if err != nil {
		return err
	}

	sinkCfgs, err := sink.LoadFile(cfg.SinksFile)
	if err != nil {
		return err
	}

	if err := validateActiveSelections(sources, sinkCfgs); err != nil {
		return err
	}

	if validateOnly {
		fmt.Printf("configuration is valid: %d sources, %d sinks\n", len(sources), len(sinkCfgs))
		return nil
	}

	sinks, closeSinks, err := sink.Build(ctx, sinkCfgs, log)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeSinks(); err != nil {
			log.Error("closing sinks failed", "error", err)
		}
	}()

	store, closeState, err := openState(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeState(); err != nil {
			log.Error("closing state store failed", "error", err)
		}
	}()

	limiter := httpx.NewHostLimiter(rate.Limit(cfg.PerHostRPS), 1)
	fetchClients := httpx.NewProxyCache(cfg.FetchTimeout, httpx.DefaultMaxBodyBytes, httpOpts...)
	scrapeClients := httpx.NewProxyCache(cfg.ScrapeTimeout, maxArticleBodyBytes, httpOpts...)
	metrics := telemetry.NewMetrics()

	harvester, err := harvest.New(harvest.Deps{
		Sources: sources,
		Fetchers: map[string]harvest.Fetcher{
			source.TypeNewsSitemap: source.NewSitemap(
				fetchClients,
				log,
				source.WithIndexConcurrency(cfg.IndexConcurrency),
				source.WithHostLimiter(limiter),
			),
		},
		Enricher:            enrich.NewScraper(scrapeClients, limiter, cfg.ArticleConcurrency, log),
		State:               store,
		Sinks:               sink.NewFanout(sinks, log),
		Metrics:             metrics,
		Log:                 log,
		Interval:            cfg.CrawlInterval,
		SourceConcurrency:   cfg.SourceConcurrency,
		ArticleConcurrency:  cfg.ArticleConcurrency,
		DeliveryConcurrency: cfg.DeliveryConcurrency,
		OutboxMaxAge:        cfg.OutboxMaxAge,
		OutboxMaxAttempts:   cfg.OutboxMaxAttempts,
		ShutdownTimeout:     cfg.ShutdownTimeout,
	})
	if err != nil {
		return err
	}

	if once {
		return runOnceMode(ctx, harvester, log)
	}

	return runDaemonMode(ctx, cfg, harvester, store, metrics, limiter, log)
}

func runOnceMode(ctx context.Context, harvester *harvest.Harvester, log *slog.Logger) error {
	crawlErr := harvester.RunOnce(ctx)

	if outboxErr := harvester.DrainOutbox(ctx); outboxErr != nil && ctx.Err() == nil {
		log.Error("outbox drain failed", "error", outboxErr)
	}

	if crawlErr == nil {
		return nil
	}

	log.Error("crawl finished with errors", "error", crawlErr)
	if harvest.FailedSources(crawlErr) >= harvester.SourceCount() {
		return fmt.Errorf("every enabled source failed")
	}
	return nil
}

func runDaemonMode(
	ctx context.Context,
	cfg *config.Config,
	harvester *harvest.Harvester,
	store managedState,
	metrics *telemetry.Metrics,
	limiter *httpx.HostLimiter,
	log *slog.Logger,
) error {
	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return harvester.Run(gctx)
	})

	if cfg.AdminAddr != "" {
		srv := telemetry.NewServer(cfg.AdminAddr, store, metrics, log)
		g.Go(func() error {
			return srv.Run(gctx, cfg.ShutdownTimeout)
		})
	}

	if cleaner, ok := store.(interface {
		RunCleanup(context.Context, *slog.Logger)
	}); ok {
		g.Go(func() error {
			cleaner.RunCleanup(gctx, log)
			return nil
		})
	}

	g.Go(func() error {
		sweepLimiterLoop(gctx, limiter)
		return nil
	})

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func sweepLimiterLoop(ctx context.Context, limiter *httpx.HostLimiter) {
	ticker := time.NewTicker(hostLimiterSweepPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			limiter.SweepIdle(hostLimiterIdleTTL)
		}
	}
}

func validateActiveSelections(sources []source.Config, sinkCfgs []sink.Config) error {
	var errs []error

	enabledSources := 0
	for _, src := range sources {
		if src.Type != source.TypeNewsSitemap {
			errs = append(errs, fmt.Errorf("source %s has unsupported type %q", src.ID, src.Type))
		}
		if src.IsEnabled() {
			enabledSources++
		}
	}
	if enabledSources == 0 {
		errs = append(errs, errors.New("no enabled sources configured"))
	}

	enabledSinks := 0
	for _, s := range sinkCfgs {
		if s.IsEnabled() {
			enabledSinks++
		}
	}
	if enabledSinks == 0 {
		errs = append(errs, errors.New("no enabled sinks configured"))
	}

	return errors.Join(errs...)
}

func openState(ctx context.Context, cfg *config.Config) (managedState, func() error, error) {
	switch cfg.StateBackend {
	case config.StateNone:
		var store state.None
		return store, store.Close, nil

	case config.StateRedis:
		store, err := state.OpenRedis(ctx, cfg.StateRedisURL, cfg.StateTTL)
		if err != nil {
			return nil, nil, err
		}
		return store, store.Close, nil

	default:
		store, err := state.OpenBolt(cfg.StatePath, cfg.StateTTL, cfg.StateCleanupInterval)
		if err != nil {
			return nil, nil, err
		}
		return store, store.Close, nil
	}
}
