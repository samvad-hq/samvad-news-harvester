package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/config"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/httpx"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestOpenStateBackends(t *testing.T) {
	t.Parallel()

	noneStore, closeNone, err := openState(context.Background(), &config.Config{StateBackend: config.StateNone})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeNone()) })
	require.NoError(t, noneStore.Ready(context.Background()))

	boltPath := filepath.Join(t.TempDir(), "state.db")
	boltStore, closeBolt, err := openState(context.Background(), &config.Config{
		StateBackend: config.StateBolt,
		StatePath:    boltPath,
		StateTTL:     time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeBolt()) })
	require.NoError(t, boltStore.Ready(context.Background()))
	require.IsType(t, (*state.Bolt)(nil), boltStore)
}

func TestValidateEnabledConfigChecksActiveEntriesAndTypes(t *testing.T) {
	t.Parallel()

	disabled := false
	enabled := true

	err := validateActiveSelections(
		[]source.Config{{ID: "s1", Type: source.TypeNewsSitemap, Enabled: &disabled}},
		[]sink.Config{{ID: "k1", Type: sink.TypeLog, Enabled: &enabled}},
	)
	require.ErrorContains(t, err, "no enabled sources")

	err = validateActiveSelections(
		[]source.Config{{ID: "s1", Type: source.TypeNewsSitemap, Enabled: &enabled}},
		[]sink.Config{{ID: "k1", Type: sink.TypeLog, Enabled: &disabled}},
	)
	require.ErrorContains(t, err, "no enabled sinks")

	err = validateActiveSelections(
		[]source.Config{{ID: "s1", Type: "rss", Enabled: &enabled}},
		[]sink.Config{{ID: "k1", Type: sink.TypeLog, Enabled: &enabled}},
	)
	require.ErrorContains(t, err, "unsupported")

	require.NoError(t, validateActiveSelections(
		[]source.Config{{ID: "s1", Type: source.TypeNewsSitemap, Enabled: &enabled}},
		[]sink.Config{{ID: "k1", Type: sink.TypeLog, Enabled: &enabled}},
	))
}

func TestExecuteEndToEndOnceAndDaemon(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"
        xmlns:news="http://www.google.com/schemas/sitemap-news/0.9">
  <url>
    <loc>`+srv.URL+`/story-1</loc>
    <news:news>
      <news:publication><news:name>Example</news:name><news:language>en</news:language></news:publication>
      <news:publication_date>2026-12-15T10:00:00Z</news:publication_date>
      <news:title>Sitemap Title</news:title>
    </news:news>
  </url>
</urlset>`)
		case "/story-1":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<html><head><meta property="og:description" content="Enriched Desc"></head><body>hello</body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	sourcesPath := filepath.Join(tmp, "sources.yaml")
	sinksPath := filepath.Join(tmp, "sinks.yaml")
	dbPath := filepath.Join(tmp, "state.db")

	require.NoError(t, os.WriteFile(sourcesPath, []byte(`sources:
  - id: ex
    name: Example
    type: news_sitemap
    url: `+srv.URL+`/sitemap.xml
    headers:
      user_agent: "samvad-test/2.0"
`), 0o600))
	require.NoError(t, os.WriteFile(sinksPath, []byte(`sinks:
  - id: log-sink
    type: log
    log:
      level: info
`), 0o600))

	adminAddr := freeAddr(t)
	cfg := &config.Config{
		AppName:              "test",
		Env:                  "test",
		LogLevel:             slog.LevelError,
		SourcesFile:          sourcesPath,
		SinksFile:            sinksPath,
		CrawlInterval:        time.Hour,
		SourceConcurrency:    2,
		IndexConcurrency:     2,
		ArticleConcurrency:   2,
		DeliveryConcurrency:  2,
		PerHostRPS:           100,
		StateBackend:         config.StateBolt,
		StatePath:            dbPath,
		StateTTL:             time.Hour,
		StateCleanupInterval: time.Hour,
		OutboxMaxAge:         time.Hour,
		OutboxMaxAttempts:    3,
		FetchTimeout:         5 * time.Second,
		ScrapeTimeout:        5 * time.Second,
		ShutdownTimeout:      2 * time.Second,
		AdminAddr:            adminAddr,
	}

	// Verify -validate succeeds and -once exits 0 end-to-end.
	require.NoError(t, execute(context.Background(), cfg, true, false, discardLogger()))
	require.NoError(t, execute(context.Background(), cfg, false, true, discardLogger(), httpx.WithPrivateNetworksAllowed()))

	// Blocking private loopback (default SSRF policy) fails all sources and makes -once exit non-zero.
	require.ErrorContains(t, execute(context.Background(), cfg, false, true, discardLogger()), "every enabled source failed")

	// Use a fresh Bolt DB so the daemon's initial crawl delivers story-1 and exposes it on /metrics.
	daemonCfg := *cfg
	daemonCfg.StatePath = filepath.Join(tmp, "daemon-state.db")

	ctx, cancel := context.WithCancel(context.Background())
	daemonDone := make(chan error, 1)
	go func() {
		daemonDone <- execute(ctx, &daemonCfg, false, false, discardLogger(), httpx.WithPrivateNetworksAllowed())
	}()

	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+adminAddr+"/readyz", nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 3*time.Second, 20*time.Millisecond)

	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+adminAddr+"/metrics", nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			return false
		}
		text := string(body)
		return strings.Contains(text, "harvester_crawl_duration_seconds") &&
			strings.Contains(text, `harvester_sink_deliveries_total{sink="log-sink",status="ok"} 1`)
	}, 3*time.Second, 20*time.Millisecond)

	cancel()
	require.NoError(t, <-daemonDone)
}
