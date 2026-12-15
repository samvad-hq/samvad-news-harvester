package sink_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func encodeTestEvent(t *testing.T, id string) news.EncodedEvent {
	t.Helper()
	enc, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: id}))
	require.NoError(t, err)
	return enc
}

type fakeSink struct {
	name string
	err  error
	mu   sync.Mutex
	sent []news.EncodedEvent
}

func (f *fakeSink) Name() string { return f.name }

func (f *fakeSink) Send(_ context.Context, evt news.EncodedEvent) error {
	if f.err != nil {
		return f.err
	}
	f.mu.Lock()
	f.sent = append(f.sent, evt)
	f.mu.Unlock()
	return nil
}

type fakeBatchSink struct {
	name       string
	batches    [][]news.EncodedEvent
	failForIDs map[string]error
}

func (f *fakeBatchSink) Name() string { return f.name }

func (f *fakeBatchSink) Send(ctx context.Context, evt news.EncodedEvent) error {
	return f.SendBatch(ctx, []news.EncodedEvent{evt})[0]
}

func (f *fakeBatchSink) SendBatch(_ context.Context, evts []news.EncodedEvent) []error {
	f.batches = append(f.batches, evts)
	errs := make([]error, len(evts))
	for i, evt := range evts {
		if err, ok := f.failForIDs[evt.Event.Article.ID]; ok {
			errs[i] = err
		}
	}
	return errs
}

func TestFanoutDeliversToEverySink(t *testing.T) {
	t.Parallel()

	a := &fakeSink{name: "a"}
	b := &fakeSink{name: "b"}
	fan := sink.NewFanout([]sink.Sink{a, b}, discardLogger())

	res := fan.Send(t.Context(), news.NewEvent("s", "S", news.Article{ID: "x"}))

	require.True(t, res.OK())
	require.NoError(t, res.Err())
	require.ElementsMatch(t, []string{"a", "b"}, res.Delivered)
	require.Empty(t, res.Failed)
	require.Len(t, a.sent, 1)
	require.Len(t, b.sent, 1)
	require.NotEmpty(t, a.sent[0].JSON)
}

func TestFanoutSendBatchAndSendSink(t *testing.T) {
	t.Parallel()

	boom := errors.New("rejected item")
	batcher := &fakeBatchSink{
		name:       "batcher",
		failForIDs: map[string]error{"id-2": boom},
	}
	single := &fakeSink{name: "single"}
	fan := sink.NewFanout([]sink.Sink{batcher, single}, discardLogger())

	evts := []news.EncodedEvent{
		encodeTestEvent(t, "id-1"),
		encodeTestEvent(t, "id-2"),
	}

	results := fan.SendBatch(t.Context(), evts)
	require.Len(t, results, 2)
	require.Len(t, batcher.batches, 1, "BatchSink must receive all events in one batch call")

	require.True(t, results[0].OK())
	require.False(t, results[1].OK())
	require.Equal(t, []string{"single"}, results[1].Delivered)
	require.ErrorIs(t, results[1].Failed["batcher"], boom)

	// SendSink targets one sink directly (used by outbox retries).
	errs, found := fan.SendSink(t.Context(), "batcher", evts)
	require.True(t, found)
	require.Len(t, errs, 2)
	require.NoError(t, errs[0])
	require.ErrorIs(t, errs[1], boom)

	_, foundMissing := fan.SendSink(t.Context(), "removed-sink", evts)
	require.False(t, foundMissing)
}

func TestPartialFailureIsNotOK(t *testing.T) {
	t.Parallel()

	boom := errors.New("webhook unreachable")
	ok := &fakeSink{name: "sqs"}
	bad := &fakeSink{name: "webhook", err: boom}
	fan := sink.NewFanout([]sink.Sink{ok, bad}, discardLogger())

	res := fan.Send(t.Context(), news.NewEvent("s", "S", news.Article{ID: "x"}))

	require.False(t, res.OK(), "one sink failed, so the article is not delivered")
	require.Equal(t, []string{"sqs"}, res.Delivered)
	require.Len(t, res.Failed, 1)
	require.ErrorIs(t, res.Failed["webhook"], boom)
	require.ErrorIs(t, res.Err(), boom)
}

func TestFanoutLogsEachFailedSink(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))

	boom := errors.New("webhook unreachable")
	fan := sink.NewFanout([]sink.Sink{&fakeSink{name: "webhook", err: boom}}, logger)

	res := fan.Send(t.Context(), news.NewEvent("s", "S", news.Article{ID: "art-1"}))
	require.False(t, res.OK())

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	require.Equal(t, "WARN", line["level"])
	require.Equal(t, "sink rejected event", line["msg"])
	require.Equal(t, "webhook", line["sink"])
	require.Equal(t, "art-1", line["article_id"])
	require.Contains(t, line["error"], "webhook unreachable")
}

func TestFanoutReportsEverySinkThatFailed(t *testing.T) {
	t.Parallel()

	first := errors.New("first down")
	second := errors.New("second down")
	fan := sink.NewFanout([]sink.Sink{
		&fakeSink{name: "a", err: first},
		&fakeSink{name: "b", err: second},
	}, discardLogger())

	res := fan.Send(t.Context(), news.NewEvent("s", "S", news.Article{ID: "x"}))

	require.False(t, res.OK())
	require.Empty(t, res.Delivered)
	require.Len(t, res.Failed, 2)
	require.ErrorIs(t, res.Err(), first)
	require.ErrorIs(t, res.Err(), second)
}

func TestFanoutWithNoSinksIsNotOK(t *testing.T) {
	t.Parallel()

	fan := sink.NewFanout(nil, discardLogger())
	res := fan.Send(t.Context(), news.NewEvent("s", "S", news.Article{ID: "x"}))

	require.False(t, res.OK(), "delivering to nothing is not delivery")
	require.Zero(t, fan.Len())
}

func TestFanoutDropsNilSinks(t *testing.T) {
	t.Parallel()

	fan := sink.NewFanout([]sink.Sink{nil, &fakeSink{name: "a"}, nil}, discardLogger())
	require.Equal(t, 1, fan.Len())
}

func TestFanoutSendsConcurrently(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{}, 3)
	release := make(chan struct{})

	blocking := func(name string) sink.Sink { return &gatedSink{name: name, gate: gate, release: release} }
	fan := sink.NewFanout([]sink.Sink{blocking("a"), blocking("b"), blocking("c")}, discardLogger())

	go func() {
		for range 3 {
			<-gate
		}
		close(release)
	}()

	res := fan.Send(t.Context(), news.NewEvent("s", "S", news.Article{ID: "x"}))
	require.True(t, res.OK())
}

type gatedSink struct {
	name    string
	gate    chan struct{}
	release chan struct{}
}

func (g *gatedSink) Name() string { return g.name }

func (g *gatedSink) Send(context.Context, news.EncodedEvent) error {
	g.gate <- struct{}{}
	<-g.release
	return nil
}
