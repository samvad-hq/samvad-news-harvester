package harvest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
)

const (
	outboxBaseBackoff     = 30 * time.Second
	outboxMaxBackoff      = 15 * time.Minute
	outboxMaxSinkCooldown = 30 * time.Second
	outboxChunkSize       = 10
)

type outboxCandidate struct {
	entry state.OutboxEntry
	event news.EncodedEvent
}

// DrainOutbox delivers due retry entries grouped by sink, drops expired or
// over-attempt items, and enforces a per-sink cooldown when a sink is down.
func (h *Harvester) DrainOutbox(ctx context.Context) error {
	now := h.deps.Clock()

	due, err := h.deps.State.DueOutbox(ctx, now, h.deps.OutboxBatchLimit)
	if err != nil {
		return fmt.Errorf("load due outbox: %w", err)
	}
	if len(due) == 0 {
		return nil
	}

	var upd state.OutboxUpdate
	bySink := make(map[string][]outboxCandidate)
	rescheduledBySink := make(map[string]int)

	for _, entry := range due {
		key := state.OutboxKey{ArticleID: entry.ArticleID, SinkID: entry.SinkID}
		if _, seen := rescheduledBySink[entry.SinkID]; !seen {
			rescheduledBySink[entry.SinkID] = 0
		}

		if reason, drop := h.shouldDropOutbox(entry, now); drop {
			upd.Drop = append(upd.Drop, key)
			h.deps.Metrics.IncOutboxDropped(entry.SinkID, reason)
			h.deps.Log.ErrorContext(ctx, "dropping outbox entry",
				"sink", entry.SinkID,
				"article_id", entry.ArticleID,
				"reason", reason,
				"attempts", entry.Attempts,
			)
			continue
		}

		if h.sinkInCooldown(entry.SinkID, now) {
			rescheduledBySink[entry.SinkID]++
			continue
		}

		var evt news.Event
		if err := json.Unmarshal(entry.Payload, &evt); err != nil {
			upd.Drop = append(upd.Drop, key)
			h.deps.Metrics.IncOutboxDropped(entry.SinkID, "corrupt_payload")
			h.deps.Log.ErrorContext(ctx, "dropping corrupt outbox entry",
				"sink", entry.SinkID,
				"article_id", entry.ArticleID,
				"error", err,
			)
			continue
		}

		bySink[entry.SinkID] = append(bySink[entry.SinkID], outboxCandidate{
			entry: entry,
			event: news.EncodedEvent{Event: evt, JSON: entry.Payload},
		})
	}

	sinkIDs := make([]string, 0, len(bySink))
	for sinkID := range bySink {
		sinkIDs = append(sinkIDs, sinkID)
	}
	slices.Sort(sinkIDs)

	for _, sinkID := range sinkIDs {
		if ctx.Err() != nil {
			break
		}
		h.drainSinkGroup(ctx, now, sinkID, bySink[sinkID], &upd, rescheduledBySink)
	}

	for sinkID, pending := range rescheduledBySink {
		h.deps.Metrics.SetOutboxPending(sinkID, int64(pending))
	}

	if len(upd.Delivered) == 0 && len(upd.Reschedule) == 0 && len(upd.Drop) == 0 {
		return nil
	}

	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.deps.ShutdownTimeout)
	defer cancel()

	if err := h.deps.State.ApplyOutbox(commitCtx, upd); err != nil {
		return fmt.Errorf("apply outbox: %w", err)
	}
	return nil
}

func (h *Harvester) drainSinkGroup(
	ctx context.Context,
	now time.Time,
	sinkID string,
	group []outboxCandidate,
	upd *state.OutboxUpdate,
	rescheduledBySink map[string]int,
) {
	if _, seen := rescheduledBySink[sinkID]; !seen {
		rescheduledBySink[sinkID] = 0
	}

	for start := 0; start < len(group); start += outboxChunkSize {
		if ctx.Err() != nil {
			return
		}

		end := min(start+outboxChunkSize, len(group))
		chunk := group[start:end]
		evts := make([]news.EncodedEvent, len(chunk))
		for i, c := range chunk {
			evts[i] = c.event
		}

		errs, ok := h.deps.Sinks.SendSink(ctx, sinkID, evts)
		if !ok {
			for _, c := range group[start:] {
				upd.Drop = append(upd.Drop, state.OutboxKey{ArticleID: c.entry.ArticleID, SinkID: sinkID})
				h.deps.Metrics.IncOutboxDropped(sinkID, "unknown_sink")
			}
			return
		}

		chunkOK := 0
		chunkFailed := 0
		canceled := false
		for i, itemErr := range errs {
			entry := chunk[i].entry
			key := state.OutboxKey{ArticleID: entry.ArticleID, SinkID: sinkID}

			if itemErr == nil {
				chunkOK++
				upd.Delivered = append(upd.Delivered, key)
				h.deps.Metrics.IncSinkDelivery(sinkID, "ok", 1)
				continue
			}
			if ctx.Err() != nil && (errors.Is(itemErr, context.Canceled) || errors.Is(itemErr, context.DeadlineExceeded)) {
				canceled = true
				continue
			}

			chunkFailed++
			h.deps.Metrics.IncSinkDelivery(sinkID, "error", 1)
			h.deps.Metrics.IncOutboxRetry(sinkID)

			entry.Attempts++
			if entry.Attempts >= h.deps.OutboxMaxAttempts {
				upd.Drop = append(upd.Drop, key)
				h.deps.Metrics.IncOutboxDropped(sinkID, "max_attempts")
				h.deps.Log.ErrorContext(ctx, "dropping outbox entry after max attempts",
					"sink", sinkID,
					"article_id", entry.ArticleID,
					"attempts", entry.Attempts,
					"error", itemErr,
				)
				continue
			}

			delay := outboxRetryDelay(entry.ArticleID, sinkID, entry.Attempts)
			entry.NextAttemptAt = now.Add(delay)
			if entry.ExpiresAt.IsZero() {
				entry.ExpiresAt = now.Add(h.deps.OutboxMaxAge)
			}
			upd.Reschedule = append(upd.Reschedule, entry)
			rescheduledBySink[sinkID]++
		}
		if canceled {
			return
		}

		if chunkOK > 0 {
			h.clearSinkCooldown(sinkID)
		}
		if chunkFailed > 0 && chunkOK == 0 {
			h.setSinkCooldown(sinkID, now.Add(outboxMaxSinkCooldown))
			rescheduledBySink[sinkID] += len(group) - end
			return
		}
	}
}

func (h *Harvester) shouldDropOutbox(entry state.OutboxEntry, now time.Time) (string, bool) {
	if !h.deps.Sinks.Has(entry.SinkID) {
		return "unknown_sink", true
	}
	if !entry.ExpiresAt.IsZero() && !now.Before(entry.ExpiresAt) {
		return "expired", true
	}
	if entry.Attempts >= h.deps.OutboxMaxAttempts {
		return "max_attempts", true
	}
	return "", false
}

func (h *Harvester) sinkInCooldown(sinkID string, now time.Time) bool {
	h.cooldownMu.Lock()
	until, ok := h.sinkCooldowns[sinkID]
	h.cooldownMu.Unlock()
	return ok && now.Before(until)
}

func (h *Harvester) setSinkCooldown(sinkID string, until time.Time) {
	h.cooldownMu.Lock()
	h.sinkCooldowns[sinkID] = until
	h.cooldownMu.Unlock()
}

func (h *Harvester) clearSinkCooldown(sinkID string) {
	h.cooldownMu.Lock()
	delete(h.sinkCooldowns, sinkID)
	h.cooldownMu.Unlock()
}

func outboxRetryDelay(articleID, sinkID string, attempt int) time.Duration {
	shift := min(max(attempt-1, 0), 6)
	base := min(outboxBaseBackoff<<shift, outboxMaxBackoff)

	jitterRange := base / 5
	if jitterRange <= 0 {
		return base
	}
	jitter := time.Duration(int64(jitterHash(articleID, sinkID, strconv.Itoa(attempt))) % int64(jitterRange))
	return base + jitter
}
