// Package harvest runs the crawl loop.
//
// Each enabled source runs on its own staggered schedule bounded by a shared
// concurrency limit. Within one source, articles flow through conditional HTTP
// sitemap fetch, state dedupe, streaming head enrichment, coalesced sink
// delivery, shutdown-safe commit, and post-commit HTTP cache update.
package harvest

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/telemetry"
	"golang.org/x/sync/errgroup"
)

const (
	defaultDeliveryBatchSize = 10
	defaultOutboxMaxAge      = 24 * time.Hour
	defaultOutboxMaxAttempts = 10
	defaultOutboxPollEvery   = 30 * time.Second
	defaultOutboxBatchLimit  = 256
	defaultShutdownTimeout   = 10 * time.Second
)

// Fetcher reads the articles a source is currently listing.
//
// Declared here, at the consumer. Sitemaps also satisfy cachedFetcher via
// FetchCached to reuse ETag, Last-Modified, and child lastmod state.
type Fetcher interface {
	Fetch(ctx context.Context, src source.Config) ([]news.Article, error)
}

type cachedFetcher interface {
	FetchCached(ctx context.Context, src source.Config, prev *source.HTTPCache) (source.FetchResult, error)
}

// Enricher fills in metadata a sitemap does not carry. Implementations may
// additionally expose EnrichOne to stream articles through enrichment without
// holding back fast hosts behind slow ones.
type Enricher interface {
	Enrich(ctx context.Context, src source.Config, arts []news.Article) []news.Article
}

type streamEnricher interface {
	EnrichOne(ctx context.Context, src source.Config, art news.Article) news.Article
}

// StateStore persists deduplicated article IDs, pending sink retries, and
// conditional HTTP cache validators.
type StateStore interface {
	Unseen(ctx context.Context, ids []string) ([]string, error)
	Commit(ctx context.Context, batch state.CommitBatch) error
	DueOutbox(ctx context.Context, now time.Time, limit int) ([]state.OutboxEntry, error)
	ApplyOutbox(ctx context.Context, upd state.OutboxUpdate) error
	GetHTTPCache(ctx context.Context, sourceID string) (*state.HTTPCache, error)
	PutHTTPCache(ctx context.Context, sourceID string, cache state.HTTPCache) error
}

// Deps configures a Harvester instance.
type Deps struct {
	Sources             []source.Config
	Fetchers            map[string]Fetcher
	Enricher            Enricher
	State               StateStore
	Sinks               *sink.Fanout
	Metrics             *telemetry.Metrics
	Log                 *slog.Logger
	Clock               func() time.Time
	Interval            time.Duration
	SourceConcurrency   int
	ArticleConcurrency  int
	DeliveryConcurrency int
	OutboxMaxAge        time.Duration
	OutboxMaxAttempts   int
	OutboxPollInterval  time.Duration
	OutboxBatchLimit    int
	ShutdownTimeout     time.Duration
}

// Harvester coordinates scheduled source crawls and durable sink delivery.
type Harvester struct {
	deps    Deps
	enabled []source.Config

	cooldownMu    sync.Mutex
	sinkCooldowns map[string]time.Time
}

// New validates dependencies and returns a ready Harvester. Fetcher bindings
// are checked for every configured source, including disabled ones, so config
// typos fail immediately at startup.
func New(d Deps) (*Harvester, error) {
	var errs []error

	if len(d.Sources) == 0 {
		errs = append(errs, errors.New("harvest: no sources configured"))
	}
	if len(d.Fetchers) == 0 {
		errs = append(errs, errors.New("harvest: no fetchers registered"))
	}
	if d.Enricher == nil {
		errs = append(errs, errors.New("harvest: enricher is required"))
	}
	if d.State == nil {
		errs = append(errs, errors.New("harvest: state store is required"))
	}
	if d.Sinks == nil || d.Sinks.Len() == 0 {
		errs = append(errs, errors.New("harvest: at least one sink is required"))
	}
	if d.Log == nil {
		errs = append(errs, errors.New("harvest: logger is required"))
	}
	if d.Interval <= 0 {
		errs = append(errs, errors.New("harvest: interval must be positive"))
	}
	if d.SourceConcurrency < 1 {
		errs = append(errs, errors.New("harvest: source concurrency must be at least 1"))
	}
	if d.DeliveryConcurrency < 1 {
		errs = append(errs, errors.New("harvest: delivery concurrency must be at least 1"))
	}

	enabled := make([]source.Config, 0, len(d.Sources))
	for _, src := range d.Sources {
		if len(d.Fetchers) > 0 {
			if _, ok := d.Fetchers[src.Type]; !ok {
				errs = append(errs, fmt.Errorf("harvest: source %s has type %q with no registered fetcher", src.ID, src.Type))
			}
		}
		if src.IsEnabled() {
			enabled = append(enabled, src)
		}
	}
	if len(d.Sources) > 0 && len(enabled) == 0 {
		errs = append(errs, errors.New("harvest: no enabled sources configured"))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	applyDepDefaults(&d)

	return &Harvester{
		deps:          d,
		enabled:       enabled,
		sinkCooldowns: make(map[string]time.Time),
	}, nil
}

func applyDepDefaults(d *Deps) {
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.ArticleConcurrency < 1 {
		d.ArticleConcurrency = 1
	}
	if d.OutboxMaxAge <= 0 {
		d.OutboxMaxAge = defaultOutboxMaxAge
	}
	if d.OutboxMaxAttempts <= 0 {
		d.OutboxMaxAttempts = defaultOutboxMaxAttempts
	}
	if d.OutboxPollInterval <= 0 {
		d.OutboxPollInterval = min(d.Interval, defaultOutboxPollEvery)
	}
	if d.OutboxBatchLimit <= 0 {
		d.OutboxBatchLimit = defaultOutboxBatchLimit
	}
	if d.ShutdownTimeout <= 0 {
		d.ShutdownTimeout = defaultShutdownTimeout
	}
}

// SourceCount returns the number of enabled sources scheduled by this Harvester.
func (h *Harvester) SourceCount() int { return len(h.enabled) }

// RunOnce crawls every enabled source once and joins per-source failures.
func (h *Harvester) RunOnce(ctx context.Context) error {
	start := time.Now()

	var (
		mu   sync.Mutex
		errs []error
	)

	var g errgroup.Group
	g.SetLimit(h.deps.SourceConcurrency)

	for _, src := range h.enabled {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			if err := h.runSource(ctx, src); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait() // Goroutines record errors into errs; none return non-nil errors.

	h.deps.Log.InfoContext(ctx, "crawl complete",
		"sources", len(h.enabled),
		"failed_sources", len(errs),
		"elapsed_ms", time.Since(start).Milliseconds(),
	)

	return errors.Join(errs...)
}

// FailedSources counts how many source errors are wrapped inside err.
func FailedSources(err error) int {
	if err == nil {
		return 0
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return len(joined.Unwrap())
	}
	return 1
}

type pipelineOutcome struct {
	delivered      int
	failedArticles int
	aborted        bool
	commitErr      error
}

func (h *Harvester) runSource(ctx context.Context, src source.Config) error {
	start := time.Now()
	log := h.deps.Log.With("source", src.ID)
	errStage := ""
	defer func() {
		h.deps.Metrics.RecordCrawl(src.ID, errStage, time.Since(start))
	}()

	articles, stagedCache, notModified, err := h.fetchSource(ctx, log, src)
	if err != nil {
		errStage = "fetch"
		return fmt.Errorf("source %s: %w", src.ID, err)
	}
	if notModified {
		log.InfoContext(ctx, "source not modified", "elapsed_ms", time.Since(start).Milliseconds())
		return nil
	}

	h.deps.Metrics.AddArticles(src.ID, "fetched", len(articles))
	if len(articles) == 0 {
		h.persistHTTPCache(ctx, log, src.ID, stagedCache)
		log.InfoContext(ctx, "source listed no articles", "elapsed_ms", time.Since(start).Milliseconds())
		return nil
	}

	fresh, err := h.selectFresh(ctx, articles)
	if err != nil {
		errStage = "state"
		return fmt.Errorf("source %s: state: %w", src.ID, err)
	}
	h.deps.Metrics.AddArticles(src.ID, "unseen", len(fresh))

	if len(fresh) == 0 {
		h.persistHTTPCache(ctx, log, src.ID, stagedCache)
		log.InfoContext(ctx, "source crawled",
			"fetched", len(articles),
			"fresh", 0,
			"delivered", 0,
			"elapsed_ms", time.Since(start).Milliseconds(),
		)
		return nil
	}

	outcome := h.deliverPipeline(ctx, src, fresh)
	if outcome.commitErr != nil {
		errStage = "state"
		return fmt.Errorf("source %s: commit state: %w", src.ID, outcome.commitErr)
	}

	// Never advance HTTP cache validators if delivery or state commit aborted early.
	if !outcome.aborted && ctx.Err() == nil {
		h.persistHTTPCache(ctx, log, src.ID, stagedCache)
	}

	log.InfoContext(ctx, "source crawled",
		"fetched", len(articles),
		"fresh", len(fresh),
		"delivered", outcome.delivered,
		"failed", outcome.failedArticles,
		"elapsed_ms", time.Since(start).Milliseconds(),
	)

	if outcome.failedArticles > 0 {
		errStage = "deliver"
		return fmt.Errorf("source %s: %d of %d articles failed delivery", src.ID, outcome.failedArticles, len(fresh))
	}
	return nil
}

func (h *Harvester) fetchSource(ctx context.Context, log *slog.Logger, src source.Config) ([]news.Article, *source.HTTPCache, bool, error) {
	fetcher := h.deps.Fetchers[src.Type]
	cf, ok := fetcher.(cachedFetcher)
	if !ok {
		arts, err := fetcher.Fetch(ctx, src)
		return arts, nil, false, err
	}

	var prev *source.HTTPCache
	cached, err := h.deps.State.GetHTTPCache(ctx, src.ID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, false, err
		}
		log.WarnContext(ctx, "load http cache failed, fetching uncached", "error", err)
	} else if cached != nil {
		prev = &source.HTTPCache{
			ETag:          cached.ETag,
			LastModified:  cached.LastModified,
			ChildLastMods: cached.ChildLastMods,
		}
	}

	res, err := cf.FetchCached(ctx, src, prev)
	if err != nil {
		return nil, nil, false, err
	}
	if res.NotModified {
		h.deps.Metrics.IncHTTPCache(src.ID, "not_modified")
		return nil, nil, true, nil
	}

	h.deps.Metrics.IncHTTPCache(src.ID, "miss")
	if res.LastModSkips > 0 {
		h.deps.Metrics.IncHTTPCache(src.ID, "lastmod_skip")
	}

	staged := res.Cache
	return res.Articles, &staged, false, nil
}

func (h *Harvester) persistHTTPCache(ctx context.Context, log *slog.Logger, sourceID string, staged *source.HTTPCache) {
	if staged == nil || ctx.Err() != nil {
		return
	}
	err := h.deps.State.PutHTTPCache(ctx, sourceID, state.HTTPCache{
		ETag:          staged.ETag,
		LastModified:  staged.LastModified,
		ChildLastMods: staged.ChildLastMods,
	})
	if err != nil {
		log.WarnContext(ctx, "persist http cache failed", "source", sourceID, "error", err)
	}
}

func (h *Harvester) selectFresh(ctx context.Context, articles []news.Article) ([]news.Article, error) {
	ids := make([]string, 0, len(articles))
	for _, a := range articles {
		ids = append(ids, a.ID)
	}

	unseen, err := h.deps.State.Unseen(ctx, ids)
	if err != nil {
		return nil, err
	}
	if len(unseen) == len(articles) {
		return articles, nil
	}

	keep := make(map[string]struct{}, len(unseen))
	for _, id := range unseen {
		keep[id] = struct{}{}
	}

	fresh := make([]news.Article, 0, len(unseen))
	for _, a := range articles {
		if _, ok := keep[a.ID]; ok {
			fresh = append(fresh, a)
		}
	}
	return fresh, nil
}

func (h *Harvester) deliverPipeline(ctx context.Context, src source.Config, fresh []news.Article) pipelineOutcome {
	batchCap := min(defaultDeliveryBatchSize, h.deps.DeliveryConcurrency)

	if !src.ShouldEnrich() {
		return h.deliverSliceBatched(ctx, src, fresh, batchCap)
	}

	se, isStream := h.deps.Enricher.(streamEnricher)
	if !isStream {
		enriched := h.deps.Enricher.Enrich(ctx, src, fresh)
		h.deps.Metrics.AddArticles(src.ID, "enriched", len(enriched))
		return h.deliverSliceBatched(ctx, src, enriched, batchCap)
	}

	return h.deliverStreamed(ctx, src, fresh, se, batchCap)
}

func (h *Harvester) deliverSliceBatched(ctx context.Context, src source.Config, arts []news.Article, batchCap int) pipelineOutcome {
	var total pipelineOutcome
	for start := 0; start < len(arts); start += batchCap {
		if ctx.Err() != nil {
			total.aborted = true
			return total
		}

		end := min(start+batchCap, len(arts))
		res := h.deliverAndCommitBatch(ctx, src, arts[start:end])
		total.delivered += res.delivered
		total.failedArticles += res.failedArticles
		if res.aborted {
			total.aborted = true
		}
		if res.commitErr != nil {
			total.commitErr = res.commitErr
			return total
		}
	}
	return total
}

func (h *Harvester) deliverStreamed(ctx context.Context, src source.Config, fresh []news.Article, se streamEnricher, batchCap int) pipelineOutcome {
	workerCount := min(h.deps.ArticleConcurrency, len(fresh))
	enrichedCh := make(chan news.Article, max(batchCap*2, workerCount*2))
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()

	var outcome pipelineOutcome
	var pipeline errgroup.Group

	pipeline.Go(func() error {
		defer close(enrichedCh)

		var eg errgroup.Group
		eg.SetLimit(workerCount)

		for _, art := range fresh {
			if streamCtx.Err() != nil {
				break
			}
			eg.Go(func() error {
				enriched := se.EnrichOne(streamCtx, src, art)
				h.deps.Metrics.AddArticles(src.ID, "enriched", 1)
				select {
				case enrichedCh <- enriched:
				case <-streamCtx.Done():
				}
				return nil
			})
		}
		_ = eg.Wait() // EnrichOne workers record no returned error; cancellation flows through streamCtx.
		return nil
	})

	pipeline.Go(func() error {
		defer stopStream()

		batch := make([]news.Article, 0, batchCap)
		for {
			first, ok := <-enrichedCh
			if !ok {
				break
			}
			if ctx.Err() != nil {
				outcome.aborted = true
				stopStream()
				break
			}

			batch = append(batch[:0], first)
			coalesceBatch(enrichedCh, &batch, batchCap)

			res := h.deliverAndCommitBatch(ctx, src, batch)
			outcome.delivered += res.delivered
			outcome.failedArticles += res.failedArticles
			if res.aborted {
				outcome.aborted = true
			}
			if res.commitErr != nil {
				outcome.commitErr = res.commitErr
				stopStream()
				break
			}
		}
		return nil
	})

	_ = pipeline.Wait() // Producer and consumer record failures on outcome directly.
	return outcome
}

// coalesceBatch performs non-blocking drains on ch until batchCap items are
// collected or ch is momentarily empty, avoiding timer goroutine overhead.
func coalesceBatch(ch <-chan news.Article, batch *[]news.Article, batchCap int) {
	for len(*batch) < batchCap {
		select {
		case next, ok := <-ch:
			if !ok {
				return
			}
			*batch = append(*batch, next)
		default:
			return
		}
	}
}

func (h *Harvester) deliverAndCommitBatch(ctx context.Context, src source.Config, batch []news.Article) pipelineOutcome {
	var out pipelineOutcome
	encs := make([]news.EncodedEvent, 0, len(batch))

	for _, art := range batch {
		enc, err := news.EncodeEvent(news.NewEvent(src.ID, src.Name, art))
		if err != nil {
			h.deps.Log.ErrorContext(ctx, "encode event failed", "source", src.ID, "article_id", art.ID, "error", err)
			out.failedArticles++
			continue
		}
		encs = append(encs, enc)
	}
	if len(encs) == 0 {
		return out
	}

	results := h.deps.Sinks.SendBatch(ctx, encs)

	now := h.deps.Clock()
	commitBatch := state.CommitBatch{
		SeenIDs: make([]string, 0, len(encs)),
	}

	for i, res := range results {
		enc := encs[i]
		for _, sinkID := range res.Delivered {
			h.deps.Metrics.IncSinkDelivery(sinkID, "ok", 1)
		}

		// Shutdown cancellation while no sink accepted the message leaves it
		// unseen instead of polluting the outbox with cancellation errors.
		if len(res.Delivered) == 0 && ctx.Err() != nil && allCanceledErrors(res.Failed) {
			out.aborted = true
			continue
		}

		commitBatch.SeenIDs = append(commitBatch.SeenIDs, enc.Event.Article.ID)
		if res.OK() {
			out.delivered++
			continue
		}

		out.failedArticles++
		for sinkID := range res.Failed {
			h.deps.Metrics.IncSinkDelivery(sinkID, "error", 1)
			attempt := 1
			delay := outboxRetryDelay(enc.Event.Article.ID, sinkID, attempt)
			commitBatch.FailedEntries = append(commitBatch.FailedEntries, state.OutboxEntry{
				ArticleID:     enc.Event.Article.ID,
				SinkID:        sinkID,
				Payload:       enc.JSON,
				Attempts:      attempt,
				NextAttemptAt: now.Add(delay),
				ExpiresAt:     now.Add(h.deps.OutboxMaxAge),
				CreatedAt:     now,
			})
		}
	}

	h.deps.Metrics.AddArticles(src.ID, "delivered", out.delivered)

	if len(commitBatch.SeenIDs) == 0 && len(commitBatch.FailedEntries) == 0 {
		return out
	}

	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.deps.ShutdownTimeout)
	defer cancel()

	if err := h.deps.State.Commit(commitCtx, commitBatch); err != nil {
		out.commitErr = err
	}
	return out
}

func allCanceledErrors(failed map[string]error) bool {
	if len(failed) == 0 {
		return false
	}
	for _, err := range failed {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return false
		}
	}
	return true
}

func jitterHash(parts ...string) uint32 {
	h := fnv.New32a()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return h.Sum32()
}
