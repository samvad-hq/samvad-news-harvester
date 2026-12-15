package harvest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/harvest"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/telemetry"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// --- fakes ------------------------------------------------------------

type fakeFetcher struct {
	articles map[string][]news.Article
	err      error
	calls    atomic.Int64
}

func (f *fakeFetcher) Fetch(_ context.Context, src source.Config) ([]news.Article, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return f.articles[src.ID], nil
}

type cachedFakeFetcher struct {
	results map[string]source.FetchResult
	err     error
	prevs   []*source.HTTPCache
	mu      sync.Mutex
}

func (f *cachedFakeFetcher) Fetch(context.Context, source.Config) ([]news.Article, error) {
	return nil, errors.New("unexpected plain Fetch call")
}

func (f *cachedFakeFetcher) FetchCached(_ context.Context, src source.Config, prev *source.HTTPCache) (source.FetchResult, error) {
	f.mu.Lock()
	f.prevs = append(f.prevs, prev)
	f.mu.Unlock()
	if f.err != nil {
		return source.FetchResult{}, f.err
	}
	return f.results[src.ID], nil
}

type fakeEnricher struct{ calls atomic.Int64 }

func (f *fakeEnricher) Enrich(_ context.Context, _ source.Config, arts []news.Article) []news.Article {
	f.calls.Add(1)
	out := make([]news.Article, len(arts))
	for i, a := range arts {
		a.Description = "enriched"
		out[i] = a
	}
	return out
}

type streamFakeEnricher struct {
	enrichOneFn func(ctx context.Context, src source.Config, art news.Article) news.Article
}

func (s *streamFakeEnricher) Enrich(ctx context.Context, src source.Config, arts []news.Article) []news.Article {
	out := make([]news.Article, len(arts))
	for i, art := range arts {
		out[i] = s.EnrichOne(ctx, src, art)
	}
	return out
}

func (s *streamFakeEnricher) EnrichOne(ctx context.Context, src source.Config, art news.Article) news.Article {
	return s.enrichOneFn(ctx, src, art)
}

type fakeState struct {
	mu           sync.Mutex
	seen         map[string]bool
	seenOrder    []string
	outbox       map[state.OutboxKey]state.OutboxEntry
	httpCache    map[string]state.HTTPCache
	unseenErr    error
	commitErr    error
	commitCtxErr error
	commitHook   func(ctx context.Context, batch state.CommitBatch)
	putCacheHook func(sourceID string)
	applied      []state.OutboxUpdate
}

func newFakeState() *fakeState {
	return &fakeState{
		seen:      map[string]bool{},
		outbox:    map[state.OutboxKey]state.OutboxEntry{},
		httpCache: map[string]state.HTTPCache{},
	}
}

func (f *fakeState) Unseen(_ context.Context, ids []string) ([]string, error) {
	if f.unseenErr != nil {
		return nil, f.unseenErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !f.seen[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (f *fakeState) Commit(ctx context.Context, batch state.CommitBatch) error {
	f.mu.Lock()
	f.commitCtxErr = ctx.Err()
	hook := f.commitHook
	err := f.commitErr
	if err == nil {
		for _, id := range batch.SeenIDs {
			f.seen[id] = true
			f.seenOrder = append(f.seenOrder, id)
		}
		for _, e := range batch.FailedEntries {
			f.outbox[state.OutboxKey{ArticleID: e.ArticleID, SinkID: e.SinkID}] = e
		}
	}
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, batch)
	}
	return err
}

func (f *fakeState) DueOutbox(_ context.Context, now time.Time, limit int) ([]state.OutboxEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var due []state.OutboxEntry
	for _, e := range f.outbox {
		if !e.NextAttemptAt.After(now) {
			due = append(due, e)
		}
	}
	slices.SortFunc(due, func(a, b state.OutboxEntry) int {
		if a.SinkID != b.SinkID {
			if a.SinkID < b.SinkID {
				return -1
			}
			return 1
		}
		if a.ArticleID < b.ArticleID {
			return -1
		}
		if a.ArticleID > b.ArticleID {
			return 1
		}
		return 0
	})
	if limit > 0 && len(due) > limit {
		due = due[:limit]
	}
	return due, nil
}

func (f *fakeState) ApplyOutbox(_ context.Context, upd state.OutboxUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, upd)
	for _, k := range upd.Delivered {
		delete(f.outbox, k)
	}
	for _, k := range upd.Drop {
		delete(f.outbox, k)
	}
	for _, e := range upd.Reschedule {
		f.outbox[state.OutboxKey{ArticleID: e.ArticleID, SinkID: e.SinkID}] = e
	}
	return nil
}

func (f *fakeState) GetHTTPCache(_ context.Context, sourceID string) (*state.HTTPCache, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.httpCache[sourceID]
	if !ok {
		return nil, nil
	}
	cp := c
	if c.ChildLastMods != nil {
		cp.ChildLastMods = make(map[string]int64, len(c.ChildLastMods))
		for k, v := range c.ChildLastMods {
			cp.ChildLastMods[k] = v
		}
	}
	return &cp, nil
}

func (f *fakeState) PutHTTPCache(_ context.Context, sourceID string, cache state.HTTPCache) error {
	f.mu.Lock()
	f.httpCache[sourceID] = cache
	hook := f.putCacheHook
	f.mu.Unlock()
	if hook != nil {
		hook(sourceID)
	}
	return nil
}

func (f *fakeState) markedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seenOrder...)
}

func (f *fakeState) outboxLen() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.outbox)
}

type recordingSink struct {
	name    string
	mu      sync.Mutex
	err     error
	got     []news.Event
	onSend  func(context.Context, news.EncodedEvent) error
	batches atomic.Int64
}

func (r *recordingSink) Name() string { return r.name }

func (r *recordingSink) Send(ctx context.Context, enc news.EncodedEvent) error {
	r.mu.Lock()
	err := r.err
	fn := r.onSend
	r.mu.Unlock()
	if fn != nil {
		if e := fn(ctx, enc); e != nil {
			return e
		}
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.got = append(r.got, enc.Event)
	r.mu.Unlock()
	return nil
}

func (r *recordingSink) events() []news.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]news.Event(nil), r.got...)
}

func (r *recordingSink) setErr(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

type recordingBatchSink struct {
	recordingSink
	perEventErr map[string]error
}

func (r *recordingBatchSink) SendBatch(ctx context.Context, evts []news.EncodedEvent) []error {
	r.batches.Add(1)
	errs := make([]error, len(evts))
	for i, enc := range evts {
		if e, ok := r.perEventErr[enc.Event.Article.ID]; ok && e != nil {
			errs[i] = e
			continue
		}
		errs[i] = r.Send(ctx, enc)
	}
	return errs
}

func testSources(ids ...string) []source.Config {
	out := make([]source.Config, 0, len(ids))
	for _, id := range ids {
		out = append(out, source.Config{
			ID:   id,
			Name: id,
			Type: source.TypeNewsSitemap,
			URL:  "https://example.com/" + id + ".xml",
		})
	}
	return out
}

func article(id string) news.Article {
	return news.Article{
		ID:    id,
		Title: "title-" + id,
		URL:   "https://example.com/" + id,
	}
}

// --- tests ------------------------------------------------------------

func TestRunOnceDeliversAndCommitsSeen(t *testing.T) {
	t.Parallel()

	fetcher := &fakeFetcher{articles: map[string][]news.Article{
		"a": {article("1"), article("2")},
	}}
	st := newFakeState()
	out := &recordingSink{name: "out"}
	metrics := telemetry.NewMetrics()

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: fetcher},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{out}, discardLogger()),
		Metrics:             metrics,
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   4,
		ArticleConcurrency:  2,
		DeliveryConcurrency: 4,
	})
	require.NoError(t, err)
	require.Equal(t, 1, h.SourceCount())

	require.NoError(t, h.RunOnce(context.Background()))

	require.Len(t, out.events(), 2)
	require.Equal(t, []string{"1", "2"}, st.markedIDs())
	require.Equal(t, "enriched", out.events()[0].Article.Description)
	require.Equal(t, "a", out.events()[0].SourceID)

	var prom bytes.Buffer
	require.NoError(t, metrics.WritePrometheus(&prom))
	require.Contains(t, prom.String(), `harvester_sink_deliveries_total{sink="out",status="ok"} 2`)
}

func TestRunOnceSkipsArticlesAlreadySeen(t *testing.T) {
	t.Parallel()

	fetcher := &fakeFetcher{articles: map[string][]news.Article{"a": {article("1"), article("2")}}}
	st := newFakeState()
	st.seen["1"] = true
	enricher := &fakeEnricher{}
	out := &recordingSink{name: "out"}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: fetcher},
		Enricher:            enricher,
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{out}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   4,
		DeliveryConcurrency: 4,
	})
	require.NoError(t, err)
	require.NoError(t, h.RunOnce(context.Background()))

	require.Len(t, out.events(), 1)
	require.Equal(t, "2", out.events()[0].Article.ID)
	require.Equal(t, []string{"2"}, st.markedIDs())
}

func TestPerSourceEnrichFalseSkipsEnricher(t *testing.T) {
	t.Parallel()

	noEnrich := false
	srcs := testSources("a")
	srcs[0].Enrich = &noEnrich

	enricher := &fakeEnricher{}
	st := newFakeState()
	out := &recordingSink{name: "out"}

	h, err := harvest.New(harvest.Deps{
		Sources:             srcs,
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": {article("1")}}}},
		Enricher:            enricher,
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{out}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 1,
	})
	require.NoError(t, err)
	require.NoError(t, h.RunOnce(context.Background()))
	require.Zero(t, enricher.calls.Load())
	require.Len(t, out.events(), 1)
}

func TestRunOnceMarksSeenAndQueuesOutboxOnPartialSinkFailure(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	fetcher := &fakeFetcher{articles: map[string][]news.Article{"a": {article("1")}}}
	st := newFakeState()
	good := &recordingSink{name: "good"}
	bad := &recordingSink{name: "bad", err: errors.New("webhook down")}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: fetcher},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{good, bad}, discardLogger()),
		Log:                 discardLogger(),
		Clock:               func() time.Time { return now },
		Interval:            time.Hour,
		SourceConcurrency:   4,
		DeliveryConcurrency: 4,
	})
	require.NoError(t, err)

	err = h.RunOnce(context.Background())
	require.Error(t, err)
	require.Len(t, good.events(), 1)
	require.Equal(t, []string{"1"}, st.markedIDs(), "partial delivery commits seen so healthy sink never gets duplicates")
	require.Equal(t, 1, st.outboxLen(), "only failed sink enters outbox")

	// Next crawl sees article 1 as seen; good never sees a duplicate.
	err = h.RunOnce(context.Background())
	require.NoError(t, err)
	require.Len(t, good.events(), 1)

	// Once bad recovers and outbox is drained, bad gets event 1 with intact JSON payload.
	bad.setErr(nil)
	now = now.Add(time.Minute)
	require.NoError(t, h.DrainOutbox(context.Background()))
	require.Len(t, bad.events(), 1)
	require.Equal(t, "1", bad.events()[0].Article.ID)
	require.Equal(t, "a", bad.events()[0].SourceID)
	require.Zero(t, st.outboxLen())
}

func TestOneFailingSourceAndDisabledSource(t *testing.T) {
	t.Parallel()

	fetcher := &failOneFetcher{
		fail: "b",
		articles: map[string][]news.Article{
			"a": {article("1")},
			"c": {article("3")},
		},
	}
	st := newFakeState()
	out := &recordingSink{name: "out"}
	disabled := false
	srcs := append(testSources("a", "b", "c"), source.Config{
		ID:      "off",
		Name:    "Off",
		Type:    source.TypeNewsSitemap,
		URL:     "https://example.com/off.xml",
		Enabled: &disabled,
	})

	h, err := harvest.New(harvest.Deps{
		Sources:             srcs,
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: fetcher},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{out}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   2,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 3, h.SourceCount())

	err = h.RunOnce(context.Background())
	require.Error(t, err)
	require.Equal(t, 1, harvest.FailedSources(err))
	require.ElementsMatch(t, []string{"1", "3"}, st.markedIDs())
}

type failOneFetcher struct {
	fail     string
	articles map[string][]news.Article
}

func (f *failOneFetcher) Fetch(_ context.Context, src source.Config) ([]news.Article, error) {
	if src.ID == f.fail {
		return nil, errors.New("403 forbidden")
	}
	return f.articles[src.ID], nil
}

func TestRunOnceRespectsSourceConcurrencyLimit(t *testing.T) {
	t.Parallel()

	fetcher := &concurrencyFetcher{}
	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a", "b", "c", "d", "e", "f"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: fetcher},
		Enricher:            &fakeEnricher{},
		State:               newFakeState(),
		Sinks:               sink.NewFanout([]sink.Sink{&recordingSink{name: "out"}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   2,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)
	require.NoError(t, h.RunOnce(context.Background()))
	require.Equal(t, int64(2), fetcher.peak.Load())
}

type concurrencyFetcher struct {
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (c *concurrencyFetcher) Fetch(context.Context, source.Config) ([]news.Article, error) {
	n := c.inFlight.Add(1)
	for {
		peak := c.peak.Load()
		if n <= peak || c.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(15 * time.Millisecond)
	c.inFlight.Add(-1)
	return nil, nil
}

func TestStreamingEnrichToDeliverHasNoStageBarrierAndCoalesces(t *testing.T) {
	t.Parallel()

	releaseSlow := make(chan struct{})
	deliveredFirst := make(chan struct{})
	var firstOnce sync.Once
	var fastEnriched atomic.Int64
	allFastQueued := make(chan struct{})
	var queuedOnce sync.Once

	batchOut := &recordingBatchSink{
		recordingSink: recordingSink{
			name: "batch",
			onSend: func(ctx context.Context, enc news.EncodedEvent) error {
				if enc.Event.Article.ID != "slow-0" {
					firstOnce.Do(func() {
						close(deliveredFirst)
						// Wait briefly until remaining fast articles finish EnrichOne
						// so the next pull deterministically observes coalescing.
						select {
						case <-allFastQueued:
						case <-ctx.Done():
						}
					})
				}
				return nil
			},
		},
	}

	enricher := &streamFakeEnricher{
		enrichOneFn: func(ctx context.Context, _ source.Config, art news.Article) news.Article {
			if art.ID == "slow-0" {
				select {
				case <-releaseSlow:
				case <-ctx.Done():
				}
				art.Description = "stream-enriched"
				return art
			}
			art.Description = "stream-enriched"
			if fastEnriched.Add(1) == 3 {
				// Give workers one scheduler turn to enqueue into enrichedCh.
				go func() {
					time.Sleep(15 * time.Millisecond)
					queuedOnce.Do(func() { close(allFastQueued) })
				}()
			}
			return art
		},
	}

	st := newFakeState()
	arts := []news.Article{article("slow-0"), article("fast-1"), article("fast-2"), article("fast-3")}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": arts}}},
		Enricher:            enricher,
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{batchOut}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		ArticleConcurrency:  4,
		DeliveryConcurrency: 10,
	})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() {
		runDone <- h.RunOnce(context.Background())
	}()

	select {
	case <-deliveredFirst:
	case <-time.After(3 * time.Second):
		queuedOnce.Do(func() { close(allFastQueued) })
		close(releaseSlow)
		t.Fatal("fast articles stalled behind slow article enrichment")
	}

	close(releaseSlow)
	require.NoError(t, <-runDone)
	require.Len(t, batchOut.events(), 4)
	require.ElementsMatch(t, []string{"slow-0", "fast-1", "fast-2", "fast-3"}, st.markedIDs())
	require.LessOrEqual(t, batchOut.batches.Load(), int64(3), "queued items coalesce into fewer batch calls")
}

func TestDeliveryRespectsConcurrencyLimit(t *testing.T) {
	t.Parallel()

	arts := make([]news.Article, 0, 8)
	for i := range 8 {
		arts = append(arts, article(fmt.Sprintf("%d", i)))
	}

	counter := &concurrencySink{name: "counter"}
	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": arts}}},
		Enricher:            &fakeEnricher{},
		State:               newFakeState(),
		Sinks:               sink.NewFanout([]sink.Sink{counter}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)
	require.NoError(t, h.RunOnce(context.Background()))

	require.LessOrEqual(t, counter.peak.Load(), int64(2))
	require.Equal(t, int64(2), counter.peak.Load())
}

type concurrencySink struct {
	name     string
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (c *concurrencySink) Name() string { return c.name }

func (c *concurrencySink) Send(context.Context, news.EncodedEvent) error {
	n := c.inFlight.Add(1)
	for {
		peak := c.peak.Load()
		if n <= peak || c.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(15 * time.Millisecond)
	c.inFlight.Add(-1)
	return nil
}

func TestDeliveredIDsKeepArticleOrder(t *testing.T) {
	t.Parallel()

	arts := []news.Article{article("1"), article("2"), article("3"), article("4")}
	st := newFakeState()

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": arts}}},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{&reverseDelaySink{name: "slow", ids: []string{"4", "3", "2", "1"}}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 4,
	})
	require.NoError(t, err)
	require.NoError(t, h.RunOnce(context.Background()))

	require.Equal(t, []string{"1", "2", "3", "4"}, st.markedIDs())
}

type reverseDelaySink struct {
	name string
	ids  []string
}

func (r *reverseDelaySink) Name() string { return r.name }

func (r *reverseDelaySink) Send(_ context.Context, evt news.EncodedEvent) error {
	for i, id := range r.ids {
		if id == evt.Event.Article.ID {
			time.Sleep(time.Duration(i+1) * 15 * time.Millisecond)
			break
		}
	}
	return nil
}

func TestCommitUsesWithoutCancelAndHTTPCacheOnlyAdvancesAfterCommit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	st := newFakeState()
	st.httpCache["a"] = state.HTTPCache{ETag: `"old"`}

	out := &recordingSink{
		name: "out",
		onSend: func(_ context.Context, _ news.EncodedEvent) error {
			// Cancel ctx after delivery has accepted the event so Commit must still persist without cancellation.
			cancel()
			return nil
		},
	}

	cf := &cachedFakeFetcher{
		results: map[string]source.FetchResult{
			"a": {
				Articles: []news.Article{article("1")},
				Cache:    source.HTTPCache{ETag: `"new"`, ChildLastMods: map[string]int64{"c": 42}},
			},
		},
	}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: cf},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{out}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 1,
		ShutdownTimeout:     2 * time.Second,
	})
	require.NoError(t, err)

	require.NoError(t, h.RunOnce(ctx))
	require.NoError(t, st.commitCtxErr, "Commit runs under WithoutCancel even if parent ctx canceled mid-flight")
	require.Equal(t, []string{"1"}, st.markedIDs())

	// Partial cancellation aborts http_cache update so next run re-checks cleanly.
	gotCache, err := st.GetHTTPCache(context.Background(), "a")
	require.NoError(t, err)
	require.Equal(t, `"old"`, gotCache.ETag)

	// Now verify Commit failure never advances http_cache, and Commit success does.
	st2 := newFakeState()
	st2.commitErr = errors.New("disk full")
	h2, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: cf},
		Enricher:            &fakeEnricher{},
		State:               st2,
		Sinks:               sink.NewFanout([]sink.Sink{&recordingSink{name: "out"}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 1,
	})
	require.NoError(t, err)
	require.ErrorContains(t, h2.RunOnce(context.Background()), "disk full")
	c2, _ := st2.GetHTTPCache(context.Background(), "a")
	require.Nil(t, c2, "failed Commit must never advance http_cache")

	st2.commitErr = nil
	require.NoError(t, h2.RunOnce(context.Background()))
	c2, err = st2.GetHTTPCache(context.Background(), "a")
	require.NoError(t, err)
	require.NotNil(t, c2)
	require.Equal(t, `"new"`, c2.ETag)
	require.Equal(t, int64(42), c2.ChildLastMods["c"])

	// Subsequent 304 NotModified response skips enrich and delivery.
	cf.results["a"] = source.FetchResult{NotModified: true}
	require.NoError(t, h2.RunOnce(context.Background()))
}

func TestDeliverStreamedDoesNotDeadlockOnCommitFailure(t *testing.T) {
	t.Parallel()

	st := newFakeState()
	st.commitErr = errors.New("bolt io error")

	arts := make([]news.Article, 0, 20)
	for i := range 20 {
		arts = append(arts, article(fmt.Sprintf("deadlock-%d", i)))
	}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": arts}}},
		Enricher:            &streamFakeEnricher{enrichOneFn: func(_ context.Context, _ source.Config, a news.Article) news.Article { return a }},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{&recordingSink{name: "out"}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		ArticleConcurrency:  4,
		DeliveryConcurrency: 1,
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- h.RunOnce(context.Background()) }()

	select {
	case runErr := <-done:
		require.ErrorContains(t, runErr, "bolt io error")
	case <-time.After(3 * time.Second):
		t.Fatal("deliverStreamed deadlocked when Commit failed")
	}
}

func TestDrainOutboxRecordsDeliveredItemsWhenChunkCancelsAndClearsPendingOnDrops(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	st := newFakeState()
	metrics := telemetry.NewMetrics()

	makePayload := func(id string) []byte {
		enc, err := news.EncodeEvent(news.NewEvent("src", "Src", article(id)))
		require.NoError(t, err)
		return enc.JSON
	}

	// Non-batch sink delivers items 0 and 2 cleanly while item 1 hits context cancellation.
	st.outbox[state.OutboxKey{ArticleID: "d0", SinkID: "out"}] = state.OutboxEntry{
		ArticleID: "d0", SinkID: "out", Payload: makePayload("d0"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "d1", SinkID: "out"}] = state.OutboxEntry{
		ArticleID: "d1", SinkID: "out", Payload: makePayload("d1"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "d2", SinkID: "out"}] = state.OutboxEntry{
		ArticleID: "d2", SinkID: "out", Payload: makePayload("d2"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}

	ctx, cancel := context.WithCancel(context.Background())
	out := &recordingSink{
		name: "out",
		onSend: func(_ context.Context, enc news.EncodedEvent) error {
			if enc.Event.Article.ID == "d1" {
				cancel()
				return context.Canceled
			}
			return nil
		},
	}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("src"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{}},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{out}, discardLogger()),
		Metrics:             metrics,
		Log:                 discardLogger(),
		Clock:               func() time.Time { return now },
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 1,
	})
	require.NoError(t, err)

	require.NoError(t, h.DrainOutbox(ctx))
	// d0 and d2 succeeded and must be removed from outbox; only d1 stays queued.
	require.Equal(t, 1, st.outboxLen())
	_, stillQueued := st.outbox[state.OutboxKey{ArticleID: "d1", SinkID: "out"}]
	require.True(t, stillQueued)

	// Force d1 expired so dropping all remaining due items sets pending gauge to 0.
	metrics.SetOutboxPending("out", 5)
	st.outbox[state.OutboxKey{ArticleID: "d1", SinkID: "out"}] = state.OutboxEntry{
		ArticleID: "d1", SinkID: "out", Payload: makePayload("d1"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Second),
	}
	require.NoError(t, h.DrainOutbox(context.Background()))
	require.Zero(t, st.outboxLen())

	var prom bytes.Buffer
	require.NoError(t, metrics.WritePrometheus(&prom))
	require.Contains(t, prom.String(), `harvester_outbox_pending{sink="out"} 0`)
}

func TestPerSourceSchedulerRunsFastSourceWithoutHeadOfLineBlocking(t *testing.T) {
	t.Parallel()

	slowRelease := make(chan struct{})
	var fastCalls atomic.Int64
	var slowInFlight atomic.Int64
	var slowMaxOverlap atomic.Int64

	fetcher := &schedulerFetcher{
		onFetch: func(ctx context.Context, src source.Config) ([]news.Article, error) {
			if src.ID == "fast" {
				fastCalls.Add(1)
				return nil, nil
			}
			cur := slowInFlight.Add(1)
			for {
				peak := slowMaxOverlap.Load()
				if cur <= peak || slowMaxOverlap.CompareAndSwap(peak, cur) {
					break
				}
			}
			defer slowInFlight.Add(-1)
			select {
			case <-slowRelease:
			case <-ctx.Done():
			}
			return nil, nil
		},
	}

	srcs := []source.Config{
		{ID: "slow", Name: "Slow", Type: source.TypeNewsSitemap, URL: "https://example.com/slow.xml", Interval: 10 * time.Millisecond},
		{ID: "fast", Name: "Fast", Type: source.TypeNewsSitemap, URL: "https://example.com/fast.xml", Interval: 20 * time.Millisecond},
	}

	h, err := harvest.New(harvest.Deps{
		Sources:             srcs,
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: fetcher},
		Enricher:            &fakeEnricher{},
		State:               newFakeState(),
		Sinks:               sink.NewFanout([]sink.Sink{&recordingSink{name: "out"}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   4,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()

	require.Eventually(t, func() bool {
		return fastCalls.Load() >= 3
	}, 2*time.Second, 10*time.Millisecond, "fast source ticks repeatedly while slow source is blocked")

	cancel()
	close(slowRelease)
	require.NoError(t, <-done)
	require.LessOrEqual(t, slowMaxOverlap.Load(), int64(1), "a source never runs overlapping crawls of itself")
}

type schedulerFetcher struct {
	onFetch func(ctx context.Context, src source.Config) ([]news.Article, error)
}

func (s *schedulerFetcher) Fetch(ctx context.Context, src source.Config) ([]news.Article, error) {
	return s.onFetch(ctx, src)
}

func TestGroupedOutboxDrainerRetriesDropsAndCooldown(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	st := newFakeState()
	metrics := telemetry.NewMetrics()

	makePayload := func(id string) []byte {
		enc, err := news.EncodeEvent(news.NewEvent("src", "Src", article(id)))
		require.NoError(t, err)
		return enc.JSON
	}

	// Queue:
	// - 2 items for batch-ok (should deliver in 1 grouped SendBatch call!)
	// - 2 items for flaky sink (fail 1st probe -> reschedule & set cooldown)
	// - 1 item already at max attempts -> dropped
	// - 1 item expired -> dropped
	// - 1 item for unknown/removed sink -> dropped
	// - 1 item with corrupt JSON payload -> dropped
	st.outbox[state.OutboxKey{ArticleID: "ok-1", SinkID: "batch-ok"}] = state.OutboxEntry{
		ArticleID: "ok-1", SinkID: "batch-ok", Payload: makePayload("ok-1"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "ok-2", SinkID: "batch-ok"}] = state.OutboxEntry{
		ArticleID: "ok-2", SinkID: "batch-ok", Payload: makePayload("ok-2"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "fail-1", SinkID: "flaky"}] = state.OutboxEntry{
		ArticleID: "fail-1", SinkID: "flaky", Payload: makePayload("fail-1"),
		Attempts: 1, NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "maxed", SinkID: "batch-ok"}] = state.OutboxEntry{
		ArticleID: "maxed", SinkID: "batch-ok", Payload: makePayload("maxed"),
		Attempts: 3, NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "expired", SinkID: "batch-ok"}] = state.OutboxEntry{
		ArticleID: "expired", SinkID: "batch-ok", Payload: makePayload("expired"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Second),
	}
	st.outbox[state.OutboxKey{ArticleID: "gone", SinkID: "removed"}] = state.OutboxEntry{
		ArticleID: "gone", SinkID: "removed", Payload: makePayload("gone"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	st.outbox[state.OutboxKey{ArticleID: "badjson", SinkID: "batch-ok"}] = state.OutboxEntry{
		ArticleID: "badjson", SinkID: "batch-ok", Payload: []byte("{corrupt"),
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}

	batchOK := &recordingBatchSink{}
	batchOK.name = "batch-ok"
	flaky := &recordingSink{name: "flaky", err: errors.New("503")}

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("src"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{}},
		Enricher:            &fakeEnricher{},
		State:               st,
		Sinks:               sink.NewFanout([]sink.Sink{batchOK, flaky}, discardLogger()),
		Metrics:             metrics,
		Log:                 discardLogger(),
		Clock:               func() time.Time { return now },
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 2,
		OutboxMaxAttempts:   3,
		OutboxMaxAge:        time.Hour,
	})
	require.NoError(t, err)

	require.NoError(t, h.DrainOutbox(context.Background()))
	require.Equal(t, int64(1), batchOK.batches.Load(), "entries for the same sink share one grouped SendSink batch")
	require.Len(t, batchOK.events(), 2)

	// fail-1 should be rescheduled with attempts=2 and future NextAttemptAt.
	require.Equal(t, 1, st.outboxLen())
	rem := st.outbox[state.OutboxKey{ArticleID: "fail-1", SinkID: "flaky"}]
	require.Equal(t, 2, rem.Attempts)
	require.True(t, rem.NextAttemptAt.After(now))

	// Even if a duplicate/new due item arrives right away for flaky while cooldown is set, cooldown skips hammering it.
	flaky.setErr(nil)
	st.outbox[state.OutboxKey{ArticleID: "fail-2", SinkID: "flaky"}] = state.OutboxEntry{
		ArticleID: "fail-2", SinkID: "flaky", Payload: makePayload("fail-2"),
		NextAttemptAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Hour),
	}
	require.NoError(t, h.DrainOutbox(context.Background()))
	require.Empty(t, flaky.events(), "per-sink cooldown prevents hammering until cooldown elapses")

	// After cooldown/backoff passes, both deliver.
	now = rem.NextAttemptAt.Add(time.Second)
	require.NoError(t, h.DrainOutbox(context.Background()))
	require.Len(t, flaky.events(), 2)
	require.Zero(t, st.outboxLen())

	var prom bytes.Buffer
	require.NoError(t, metrics.WritePrometheus(&prom))
	require.Contains(t, prom.String(), `harvester_outbox_dropped_total{reason="expired",sink="batch-ok"} 1`)
	require.Contains(t, prom.String(), `harvester_outbox_dropped_total{reason="max_attempts",sink="batch-ok"} 1`)
	require.Contains(t, prom.String(), `harvester_outbox_dropped_total{reason="unknown_sink",sink="removed"} 1`)
	require.Contains(t, prom.String(), `harvester_outbox_dropped_total{reason="corrupt_payload",sink="batch-ok"} 1`)
}

func TestHarvesterWorksWithRealBoltStore(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	boltStore, err := state.OpenBolt(dbPath, time.Hour, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, boltStore.Close()) })

	good := &recordingSink{name: "good"}
	bad := &recordingSink{name: "bad", err: errors.New("temporary outage")}
	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": {article("bolt-1")}}}},
		Enricher:            &fakeEnricher{},
		State:               boltStore,
		Sinks:               sink.NewFanout([]sink.Sink{good, bad}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)

	err = h.RunOnce(context.Background())
	require.Error(t, err)
	require.Len(t, good.events(), 1)

	// Re-run does not duplicate to good.
	require.NoError(t, h.RunOnce(context.Background()))
	require.Len(t, good.events(), 1)

	// Recover bad and verify Run's outbox loop delivers it cleanly.
	bad.setErr(nil)
	due, err := boltStore.DueOutbox(context.Background(), time.Now().Add(24*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, due, 1)

	now := time.Now().Add(time.Minute)
	h2, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{}},
		Enricher:            &fakeEnricher{},
		State:               boltStore,
		Sinks:               sink.NewFanout([]sink.Sink{good, bad}, discardLogger()),
		Log:                 discardLogger(),
		Clock:               func() time.Time { return now },
		Interval:            time.Hour,
		OutboxPollInterval:  10 * time.Millisecond,
		SourceConcurrency:   1,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h2.Run(ctx) }()

	require.Eventually(t, func() bool {
		return len(bad.events()) == 1
	}, 2*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}

func TestRunOnceReturnsPromptlyOnCancellation(t *testing.T) {
	t.Parallel()

	block := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &blockingFetcher{block: block}},
		Enricher:            &fakeEnricher{},
		State:               newFakeState(),
		Sinks:               sink.NewFanout([]sink.Sink{&recordingSink{name: "out"}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 1,
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- h.RunOnce(ctx) }()
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(block)
		t.Fatal("RunOnce deadlocked on cancellation")
	}
	close(block)
}

type blockingFetcher struct{ block chan struct{} }

func (b *blockingFetcher) Fetch(ctx context.Context, _ source.Config) ([]news.Article, error) {
	select {
	case <-b.block:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestFailedSourcesCountsWrappedErrorsAndSummaryError(t *testing.T) {
	t.Parallel()

	require.Equal(t, 0, harvest.FailedSources(nil))
	require.Equal(t, 1, harvest.FailedSources(fmt.Errorf("source a: %w", errors.New("boom"))))
	require.Equal(t, 2, harvest.FailedSources(errors.Join(
		fmt.Errorf("source a: %w", errors.New("boom")),
		fmt.Errorf("source b: %w", errors.New("boom")),
	)))

	bad := &recordingSink{name: "bad", err: errors.New("webhook down")}
	h, err := harvest.New(harvest.Deps{
		Sources:             testSources("a"),
		Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"a": {article("1"), article("2"), article("3")}}}},
		Enricher:            &fakeEnricher{},
		State:               newFakeState(),
		Sinks:               sink.NewFanout([]sink.Sink{bad}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		DeliveryConcurrency: 2,
	})
	require.NoError(t, err)

	err = h.RunOnce(context.Background())
	require.ErrorContains(t, err, "3 of 3 articles failed delivery")
}

func TestNewRejectsMissingDependencies(t *testing.T) {
	t.Parallel()

	valid := func() harvest.Deps {
		return harvest.Deps{
			Sources:             testSources("a"),
			Fetchers:            map[string]harvest.Fetcher{source.TypeNewsSitemap: &fakeFetcher{}},
			Enricher:            &fakeEnricher{},
			State:               newFakeState(),
			Sinks:               sink.NewFanout([]sink.Sink{&recordingSink{name: "out"}}, discardLogger()),
			Log:                 discardLogger(),
			Interval:            time.Minute,
			SourceConcurrency:   1,
			DeliveryConcurrency: 1,
		}
	}

	disabled := false
	mutate := map[string]func(*harvest.Deps){
		"no sources":           func(d *harvest.Deps) { d.Sources = nil },
		"all sources disabled": func(d *harvest.Deps) { d.Sources[0].Enabled = &disabled },
		"no fetchers":          func(d *harvest.Deps) { d.Fetchers = nil },
		"unknown source type":  func(d *harvest.Deps) { d.Sources[0].Type = "rss" },
		"nil enricher":         func(d *harvest.Deps) { d.Enricher = nil },
		"nil state":            func(d *harvest.Deps) { d.State = nil },
		"nil sinks":            func(d *harvest.Deps) { d.Sinks = nil },
		"nil log":              func(d *harvest.Deps) { d.Log = nil },
		"zero interval":        func(d *harvest.Deps) { d.Interval = 0 },
		"zero source conc":     func(d *harvest.Deps) { d.SourceConcurrency = 0 },
		"zero delivery conc":   func(d *harvest.Deps) { d.DeliveryConcurrency = 0 },
	}
	for name, fn := range mutate {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := valid()
			fn(&d)
			_, err := harvest.New(d)
			require.Error(t, err)
		})
	}
}
