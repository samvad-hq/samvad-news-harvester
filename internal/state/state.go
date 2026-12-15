// Package state provides durable storage for seen article IDs, per-sink
// delivery outbox retries, and conditional HTTP cache validators.
//
// Three backends share this domain contract: Bolt for single-host local disk,
// Redis for ephemeral container platforms, and None when persistence is disabled.
package state

import (
	"context"
	"time"
)

// HTTPCache holds conditional HTTP validators and sitemap index child lastmod
// timestamps for one source across crawls.
type HTTPCache struct {
	ETag          string           `json:"etag,omitempty"`
	LastModified  string           `json:"last_modified,omitempty"`
	ChildLastMods map[string]int64 `json:"child_last_mods,omitempty"`
}

// OutboxKey uniquely identifies one pending delivery per article and sink.
type OutboxKey struct {
	ArticleID string
	SinkID    string
}

// OutboxEntry stores a single failed sink delivery awaiting retry.
type OutboxEntry struct {
	ArticleID     string    `json:"article_id"`
	SinkID        string    `json:"sink_id"`
	Payload       []byte    `json:"payload"`
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// CommitBatch atomically persists seen article IDs alongside any failed sink
// deliveries that require background outbox retry.
type CommitBatch struct {
	SeenIDs       []string
	FailedEntries []OutboxEntry
}

// OutboxUpdate records the outcome of retrying a batch of outbox entries.
type OutboxUpdate struct {
	Delivered  []OutboxKey
	Reschedule []OutboxEntry
	Drop       []OutboxKey
}

// None is the stateless backend used when STATE_BACKEND=none.
type None struct{}

// Unseen returns unique IDs in input order.
func (None) Unseen(_ context.Context, ids []string) ([]string, error) {
	return dedupePreserveOrder(ids), nil
}

// Commit is a no-op for the stateless backend.
func (None) Commit(context.Context, CommitBatch) error { return nil }

// DueOutbox returns nothing for the stateless backend.
func (None) DueOutbox(context.Context, time.Time, int) ([]OutboxEntry, error) { return nil, nil }

// ApplyOutbox is a no-op for the stateless backend.
func (None) ApplyOutbox(context.Context, OutboxUpdate) error { return nil }

// GetHTTPCache always misses for the stateless backend.
func (None) GetHTTPCache(context.Context, string) (*HTTPCache, error) { return nil, nil }

// PutHTTPCache is a no-op for the stateless backend.
func (None) PutHTTPCache(context.Context, string, HTTPCache) error { return nil }

// Ready always reports healthy for the stateless backend.
func (None) Ready(context.Context) error { return nil }

// Close is a no-op for the stateless backend.
func (None) Close() error { return nil }

func dedupePreserveOrder(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}

	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))

	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}

	return out
}
