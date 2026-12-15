package harvest

import (
	"context"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"golang.org/x/sync/errgroup"
)

const maxStartupSpread = 30 * time.Second

// Run starts an independent staggered crawl scheduler per enabled source plus a
// background outbox drainer, returning nil once ctx is cancelled.
func (h *Harvester) Run(ctx context.Context) error {
	h.deps.Log.InfoContext(ctx, "harvester starting",
		"sources", len(h.enabled),
		"sinks", h.deps.Sinks.Len(),
		"interval", h.deps.Interval.String(),
		"source_concurrency", h.deps.SourceConcurrency,
		"article_concurrency", h.deps.ArticleConcurrency,
		"delivery_concurrency", h.deps.DeliveryConcurrency,
	)

	sem := make(chan struct{}, h.deps.SourceConcurrency)
	var g errgroup.Group

	for idx, src := range h.enabled {
		g.Go(func() error {
			h.runSourceLoop(ctx, sem, idx, src)
			return nil
		})
	}

	g.Go(func() error {
		h.runOutboxLoop(ctx)
		return nil
	})

	_ = g.Wait() // Scheduler loops stop on ctx cancellation and log crawl errors locally.
	h.deps.Log.InfoContext(ctx, "harvester stopping", "reason", context.Cause(ctx))
	return nil
}

func (h *Harvester) runSourceLoop(ctx context.Context, sem chan struct{}, idx int, src source.Config) {
	interval := src.Interval
	if interval <= 0 {
		interval = h.deps.Interval
	}

	if delay := h.sourceStartDelay(idx, len(h.enabled), interval); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}

	h.crawlWithSemaphore(ctx, sem, src)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.crawlWithSemaphore(ctx, sem, src)
		}
	}
}

func (h *Harvester) crawlWithSemaphore(ctx context.Context, sem chan struct{}, src source.Config) {
	if ctx.Err() != nil {
		return
	}

	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return
	}

	if ctx.Err() != nil {
		return
	}

	if err := h.runSource(ctx, src); err != nil && ctx.Err() == nil {
		h.deps.Log.ErrorContext(ctx, "source crawl failed", "source", src.ID, "error", err)
	}
}

func (h *Harvester) runOutboxLoop(ctx context.Context) {
	ticker := time.NewTicker(h.deps.OutboxPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := h.DrainOutbox(ctx); err != nil && ctx.Err() == nil {
				h.deps.Log.ErrorContext(ctx, "outbox drain failed", "error", err)
			}
		}
	}
}

func (h *Harvester) sourceStartDelay(idx, count int, interval time.Duration) time.Duration {
	if idx == 0 || count <= 1 {
		return 0
	}

	spreadWindow := min(interval/2, maxStartupSpread)
	if spreadWindow <= 0 {
		return 0
	}

	slot := spreadWindow * time.Duration(idx) / time.Duration(count)
	jitterBudget := max(spreadWindow/time.Duration(count), time.Millisecond)
	jitter := time.Duration(int64(jitterHash(h.enabled[idx].ID)) % int64(jitterBudget))
	return min(slot+jitter, spreadWindow)
}
