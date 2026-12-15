package sink_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/stretchr/testify/require"
)

func TestLogSinkWritesTheEvent(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	s := sink.NewLog("local-log", sink.LogConfig{Level: "info"}, logger)
	require.Equal(t, "local-log", s.Name())

	enc, err := news.EncodeEvent(news.NewEvent("thehindu", "The Hindu", news.Article{
		ID:    "abc",
		Title: "Headline",
		URL:   "https://www.thehindu.com/story",
	}))
	require.NoError(t, err)
	require.NoError(t, s.Send(t.Context(), enc))

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	require.Equal(t, "article", line["msg"])
	require.Equal(t, "thehindu", line["source_id"])
	require.Equal(t, "abc", line["article_id"])
	require.Equal(t, "https://www.thehindu.com/story", line["url"])
}

func TestHTTPSinkPostsTheEvent(t *testing.T) {
	t.Parallel()

	var got news.Event
	var gotAuth, gotMethod, gotContentType string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	s, err := sink.NewHTTP("webhook", sink.HTTPConfig{
		URL:     srv.URL,
		Method:  "POST",
		Timeout: 5 * time.Second,
		Headers: map[string]string{"Authorization": "Bearer secret"},
	})
	require.NoError(t, err)
	require.Equal(t, "webhook", s.Name())

	enc, err := news.EncodeEvent(news.NewEvent("thehindu", "The Hindu", news.Article{ID: "abc"}))
	require.NoError(t, err)
	require.NoError(t, s.Send(t.Context(), enc))

	require.Equal(t, "POST", gotMethod)
	require.Equal(t, "Bearer secret", gotAuth)
	require.Equal(t, "application/json", gotContentType)
	require.Equal(t, "abc", got.Article.ID)
}

func TestHTTPSinkBatchModePostsJSONArrayInOneRequest(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	var received []news.Event

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&received))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s, err := sink.NewHTTP("webhook-batch", sink.HTTPConfig{
		URL:     srv.URL,
		Method:  "POST",
		Timeout: 5 * time.Second,
		Batch:   true,
	})
	require.NoError(t, err)

	e1, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "1"}))
	require.NoError(t, err)
	e2, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "2"}))
	require.NoError(t, err)

	errs := s.SendBatch(t.Context(), []news.EncodedEvent{e1, e2})
	require.Equal(t, []error{nil, nil}, errs)
	require.Equal(t, int32(1), requests.Load())
	require.Len(t, received, 2)
	require.Equal(t, "1", received[0].Article.ID)
	require.Equal(t, "2", received[1].Article.ID)
}

func TestHTTPSinkReportsAnErrorStatus(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream exploded"))
	}))
	defer srv.Close()

	s, err := sink.NewHTTP("webhook", sink.HTTPConfig{URL: srv.URL, Method: "POST", Timeout: 5 * time.Second})
	require.NoError(t, err)

	enc, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "x"}))
	require.NoError(t, err)

	err = s.Send(t.Context(), enc)
	require.ErrorContains(t, err, "500")
	require.ErrorContains(t, err, "upstream exploded")
}

func TestHTTPSinkErrorDoesNotLeakTheWebhookSecretPath(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	host := strings.TrimPrefix(srv.URL, "http://")
	const secretPath = "/services/T00000000/B00000000/xxxxxxxxxxxxxxxxxxxxxxxx"
	webhookURL := srv.URL + secretPath
	srv.Close()

	s, err := sink.NewHTTP("webhook", sink.HTTPConfig{URL: webhookURL, Method: "POST", Timeout: 2 * time.Second})
	require.NoError(t, err)

	enc, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "x"}))
	require.NoError(t, err)

	sendErr := s.Send(t.Context(), enc)
	require.Error(t, sendErr)
	require.NotContains(t, sendErr.Error(), "T00000000")
	require.NotContains(t, sendErr.Error(), secretPath)
	require.Contains(t, sendErr.Error(), host)
}

func TestHTTPSinkHonoursCancellation(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer func() { close(release); srv.Close() }()

	s, err := sink.NewHTTP("webhook", sink.HTTPConfig{URL: srv.URL, Method: "POST", Timeout: 5 * time.Second})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	enc, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "x"}))
	require.NoError(t, err)

	require.ErrorIs(t, s.Send(ctx, enc), context.Canceled)
}
