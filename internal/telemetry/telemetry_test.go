package telemetry_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/telemetry"
	"github.com/stretchr/testify/require"
)

type readyFunc func(context.Context) error

func (f readyFunc) Ready(ctx context.Context) error {
	return f(ctx)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestHealthzAndReadyzEndpoints(t *testing.T) {
	t.Parallel()

	t.Run("healthz returns ok", func(t *testing.T) {
		t.Parallel()

		srv := telemetry.NewServer("127.0.0.1:0", nil, nil, discardLogger())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()

		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, "ok", body["status"])
	})

	t.Run("readyz returns ready when checker passes", func(t *testing.T) {
		t.Parallel()

		checker := readyFunc(func(context.Context) error { return nil })
		srv := telemetry.NewServer("127.0.0.1:0", checker, nil, discardLogger())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()

		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, "ready", body["status"])
	})

	t.Run("readyz returns 503 without leaking upstream error details", func(t *testing.T) {
		t.Parallel()

		const secret = "redis://user:supersecret@internal-redis:6379/0"
		checker := readyFunc(func(context.Context) error {
			return errors.New("dial " + secret + ": connection refused")
		})
		srv := telemetry.NewServer("127.0.0.1:0", checker, nil, discardLogger())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()

		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.NotContains(t, rec.Body.String(), "supersecret")
		require.NotContains(t, rec.Body.String(), "internal-redis")

		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, "unavailable", body["status"])
	})

	t.Run("rejects non-GET methods", func(t *testing.T) {
		t.Parallel()

		srv := telemetry.NewServer("127.0.0.1:0", nil, nil, discardLogger())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/healthz", nil)
		rec := httptest.NewRecorder()

		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})
}

func TestMetricsPrometheusOutputAndConcurrency(t *testing.T) {
	t.Parallel()

	m := telemetry.NewMetrics()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.RecordCrawl("thehindu", "", 250*time.Millisecond)
			m.RecordCrawl("ndtv", "fetch", 50*time.Millisecond)
			m.IncHTTPCache("thehindu", "hit_304")
			m.AddArticles("thehindu", "fetched", 12)
			m.IncSinkDelivery("sqs-main", "ok", 10)
			m.SetOutboxPending("http-hook", 3)
			m.IncOutboxRetry("http-hook")
			m.IncOutboxDropped("http-hook", "expired")
		}()
	}
	wg.Wait()

	// Nil receiver calls must be safe no-ops.
	var nilMetrics *telemetry.Metrics
	nilMetrics.RecordCrawl("x", "", time.Second)
	nilMetrics.IncHTTPCache("x", "miss")
	nilMetrics.AddArticles("x", "fetched", 1)
	nilMetrics.IncSinkDelivery("s", "ok", 1)
	nilMetrics.SetOutboxPending("s", 1)
	nilMetrics.IncOutboxRetry("s")
	nilMetrics.IncOutboxDropped("s", "expired")

	srv := telemetry.NewServer("127.0.0.1:0", nil, m, discardLogger())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/plain")

	out := rec.Body.String()
	require.Contains(t, out, `harvester_source_errors_total{source="ndtv",stage="fetch"} 8`)
	require.Contains(t, out, `harvester_http_cache_total{outcome="hit_304",source="thehindu"} 8`)
	require.Contains(t, out, `harvester_articles_total{source="thehindu",stage="fetched"} 96`)
	require.Contains(t, out, `harvester_sink_deliveries_total{sink="sqs-main",status="ok"} 80`)
	require.Contains(t, out, `harvester_outbox_pending{sink="http-hook"} 3`)
	require.Contains(t, out, `harvester_outbox_retries_total{sink="http-hook"} 8`)
	require.Contains(t, out, `harvester_outbox_dropped_total{reason="expired",sink="http-hook"} 8`)
	require.Contains(t, out, `harvester_crawl_duration_seconds_count{source="thehindu"} 8`)
	require.Contains(t, out, `harvester_crawl_duration_seconds_bucket{source="thehindu",le="0.25"} 8`)
	require.Contains(t, out, `harvester_crawl_duration_seconds_bucket{source="thehindu",le="+Inf"} 8`)
}

func TestMetricsEscapesLabelValues(t *testing.T) {
	t.Parallel()

	m := telemetry.NewMetrics()
	m.IncHTTPCache("bad\"src\\\n", "miss")

	var b strings.Builder
	require.NoError(t, m.WritePrometheus(&b))

	require.Contains(t, b.String(), `source="bad\"src\\\n"`)
}

func TestServerServeAndGracefulShutdown(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	m := telemetry.NewMetrics()
	srv := telemetry.NewServer(ln.Addr().String(), nil, m, discardLogger())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx, ln, 2*time.Second)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/healthz", nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close() // response body not needed for status check
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cancel()
	require.NoError(t, <-errCh)
}
