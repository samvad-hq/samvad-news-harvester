package config_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/config"
	"github.com/stretchr/testify/require"
)

func TestLoadUsesDefaults(t *testing.T) {
	cfg, err := config.Load()
	require.NoError(t, err)

	require.Equal(t, "samvad-news-harvester", cfg.AppName)
	require.Equal(t, "development", cfg.Env)
	require.Equal(t, slog.LevelInfo, cfg.LogLevel)
	require.Equal(t, "./configs/sources.yaml", cfg.SourcesFile)
	require.Equal(t, "./configs/sinks.yaml", cfg.SinksFile)
	require.Equal(t, 15*time.Minute, cfg.CrawlInterval)
	require.Equal(t, 8, cfg.SourceConcurrency)
	require.Equal(t, 4, cfg.IndexConcurrency)
	require.Equal(t, 10, cfg.ArticleConcurrency)
	require.Equal(t, 8, cfg.DeliveryConcurrency)
	require.InDelta(t, 2.0, cfg.PerHostRPS, 0.001)
	require.Equal(t, "bolt", cfg.StateBackend)
	require.Equal(t, "./data/state.db", cfg.StatePath)
	require.Equal(t, 120*time.Hour, cfg.StateTTL)
	require.Equal(t, 12*time.Hour, cfg.StateCleanupInterval)
	require.Equal(t, 24*time.Hour, cfg.OutboxMaxAge)
	require.Equal(t, 10, cfg.OutboxMaxAttempts)
	require.Equal(t, 30*time.Second, cfg.FetchTimeout)
	require.Equal(t, 15*time.Second, cfg.ScrapeTimeout)
	require.Equal(t, 10*time.Second, cfg.ShutdownTimeout)
	require.Equal(t, "127.0.0.1:8080", cfg.AdminAddr)
}

func TestLoadReadsEnvironment(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("CRAWL_INTERVAL", "90s")
	t.Setenv("SOURCE_CONCURRENCY", "4")
	t.Setenv("INDEX_CONCURRENCY", "2")
	t.Setenv("DELIVERY_CONCURRENCY", "3")
	t.Setenv("STATE_BACKEND", "none")
	t.Setenv("PER_HOST_RPS", "0.5")
	t.Setenv("SHUTDOWN_TIMEOUT", "15s")
	t.Setenv("ADMIN_ADDR", ":9090")

	cfg, err := config.Load()
	require.NoError(t, err)

	require.Equal(t, "production", cfg.Env)
	require.Equal(t, slog.LevelDebug, cfg.LogLevel)
	require.Equal(t, 90*time.Second, cfg.CrawlInterval)
	require.Equal(t, 4, cfg.SourceConcurrency)
	require.Equal(t, 2, cfg.IndexConcurrency)
	require.Equal(t, 3, cfg.DeliveryConcurrency)
	require.Equal(t, "none", cfg.StateBackend)
	require.InDelta(t, 0.5, cfg.PerHostRPS, 0.001)
	require.Equal(t, 15*time.Second, cfg.ShutdownTimeout)
	require.Equal(t, ":9090", cfg.AdminAddr)
}

func TestLogLevelParsing(t *testing.T) {
	tests := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"info":    slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
	}

	for in, expected := range tests {
		t.Run(in, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", in)
			cfg, err := config.Load()
			require.NoError(t, err)
			require.Equal(t, expected, cfg.LogLevel)
		})
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "unparseable duration", key: "CRAWL_INTERVAL", value: "fifteen minutes"},
		{name: "zero interval", key: "CRAWL_INTERVAL", value: "0s"},
		{name: "negative interval", key: "CRAWL_INTERVAL", value: "-5m"},
		{name: "unparseable int", key: "SOURCE_CONCURRENCY", value: "lots"},
		{name: "zero concurrency", key: "SOURCE_CONCURRENCY", value: "0"},
		{name: "zero index concurrency", key: "INDEX_CONCURRENCY", value: "0"},
		{name: "unknown log level", key: "LOG_LEVEL", value: "verbose"},
		{name: "unknown state backend", key: "STATE_BACKEND", value: "postgres"},
		{name: "zero per-host rate", key: "PER_HOST_RPS", value: "0"},
		{name: "unparseable delivery concurrency", key: "DELIVERY_CONCURRENCY", value: "some"},
		{name: "zero delivery concurrency", key: "DELIVERY_CONCURRENCY", value: "0"},
		{name: "zero shutdown timeout", key: "SHUTDOWN_TIMEOUT", value: "0s"},
		{name: "zero outbox max age", key: "OUTBOX_MAX_AGE", value: "0s"},
		{name: "zero outbox max attempts", key: "OUTBOX_MAX_ATTEMPTS", value: "0"},
		{name: "invalid admin addr", key: "ADMIN_ADDR", value: "not-a-host-port"},
		{name: "invalid admin port", key: "ADMIN_ADDR", value: "127.0.0.1:99999"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, tt.value)
			_, err := config.Load()
			require.Error(t, err)
		})
	}
}

func TestValidateRejectsBoltWithoutPath(t *testing.T) {
	t.Setenv("STATE_BACKEND", "bolt")
	t.Setenv("STATE_PATH", "")

	_, err := config.Load()
	require.ErrorContains(t, err, "STATE_PATH")
}

func TestNoneBackendDoesNotNeedAPathOrOutboxLimits(t *testing.T) {
	t.Setenv("STATE_BACKEND", "none")
	t.Setenv("STATE_PATH", "")
	t.Setenv("OUTBOX_MAX_AGE", "0s")
	t.Setenv("OUTBOX_MAX_ATTEMPTS", "0")

	cfg, err := config.Load()
	require.NoError(t, err)
	require.Equal(t, config.StateNone, cfg.StateBackend)
}

func TestEmptyAdminAddrDisablesServer(t *testing.T) {
	t.Setenv("ADMIN_ADDR", "")

	cfg, err := config.Load()
	require.NoError(t, err)
	require.Equal(t, "", cfg.AdminAddr)
}

func TestLoadReportsBothParseAndValidateErrors(t *testing.T) {
	t.Setenv("SOURCE_CONCURRENCY", "lots")
	t.Setenv("STATE_BACKEND", "redis")

	_, err := config.Load()
	require.Error(t, err)
	require.ErrorContains(t, err, "SOURCE_CONCURRENCY")
	require.ErrorContains(t, err, "STATE_REDIS_URL")
}

func TestParseErrorDoesNotProduceSpuriousValidateError(t *testing.T) {
	t.Setenv("CRAWL_INTERVAL", "invalid")

	_, err := config.Load()
	require.Error(t, err)
	require.ErrorContains(t, err, "CRAWL_INTERVAL")
	require.ErrorContains(t, err, "not a duration")
	require.NotContains(t, err.Error(), "must be positive")
}

func TestExplicitlyEmptySourcesFileIsError(t *testing.T) {
	t.Setenv("SOURCES_FILE", "")

	_, err := config.Load()
	require.Error(t, err)
	require.ErrorContains(t, err, "SOURCES_FILE")
}

func TestRedisBackendValidation(t *testing.T) {
	t.Run("rejects a missing url", func(t *testing.T) {
		t.Setenv("STATE_BACKEND", "redis")
		_, err := config.Load()
		require.ErrorContains(t, err, "STATE_REDIS_URL")
	})

	t.Run("accepts a url", func(t *testing.T) {
		t.Setenv("STATE_BACKEND", "redis")
		t.Setenv("STATE_REDIS_URL", "redis://localhost:6379/0")

		cfg, err := config.Load()
		require.NoError(t, err)
		require.Equal(t, config.StateRedis, cfg.StateBackend)
		require.Equal(t, "redis://localhost:6379/0", cfg.StateRedisURL)
	})

	t.Run("does not require a cleanup interval", func(t *testing.T) {
		t.Setenv("STATE_BACKEND", "redis")
		t.Setenv("STATE_REDIS_URL", "redis://localhost:6379/0")
		t.Setenv("STATE_CLEANUP_INTERVAL", "0s")

		_, err := config.Load()
		require.NoError(t, err)
	})

	t.Run("bolt requires a cleanup interval", func(t *testing.T) {
		t.Setenv("STATE_BACKEND", "bolt")
		t.Setenv("STATE_CLEANUP_INTERVAL", "0s")

		_, err := config.Load()
		require.ErrorContains(t, err, "STATE_CLEANUP_INTERVAL")
	})

	t.Run("unknown backend lists valid options", func(t *testing.T) {
		t.Setenv("STATE_BACKEND", "memcached")
		_, err := config.Load()
		require.ErrorContains(t, err, "bolt")
		require.ErrorContains(t, err, "redis")
		require.ErrorContains(t, err, "none")
	})
}
