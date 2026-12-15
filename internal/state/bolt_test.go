package state_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func openTestBolt(t *testing.T, ttl, cleanup time.Duration) *state.Bolt {
	t.Helper()

	store, err := state.OpenBolt(filepath.Join(t.TempDir(), "state.db"), ttl, cleanup)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	return store
}

func TestBoltUnseenAndCommitSeen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := openTestBolt(t, time.Hour, time.Hour)

	shaA := news.ID("https://example.com/story-a")
	shaB := news.ID("https://example.com/story-b")

	unseen, err := store.Unseen(ctx, []string{shaA, "short-1", shaA, shaB, "short-1"})
	require.NoError(t, err)
	require.Equal(t, []string{shaA, "short-1", shaB}, unseen, "preserves order and drops duplicates")

	require.NoError(t, store.Commit(ctx, state.CommitBatch{
		SeenIDs: []string{shaA, "short-1"},
	}))

	unseen, err = store.Unseen(ctx, []string{shaA, "short-1", shaB, "short-2"})
	require.NoError(t, err)
	require.Equal(t, []string{shaB, "short-2"}, unseen)
}

func TestBoltExpiredIDsReadAsUnseenAndCleanupRemovesThem(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := openTestBolt(t, -time.Second, time.Hour)

	shaA := news.ID("https://example.com/expired")
	require.NoError(t, store.Commit(ctx, state.CommitBatch{
		SeenIDs: []string{shaA, "short-exp"},
	}))

	unseen, err := store.Unseen(ctx, []string{shaA, "short-exp"})
	require.NoError(t, err)
	require.Equal(t, []string{shaA, "short-exp"}, unseen)

	removed, err := store.Cleanup(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, removed)

	removed, err = store.Cleanup(ctx)
	require.NoError(t, err)
	require.Zero(t, removed)
}

func TestBoltStateSurvivesReopen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	id := news.ID("https://example.com/persisted")

	first, err := state.OpenBolt(path, time.Hour, time.Hour)
	require.NoError(t, err)
	require.NoError(t, first.Commit(ctx, state.CommitBatch{SeenIDs: []string{id}}))
	require.NoError(t, first.Close())

	second, err := state.OpenBolt(path, time.Hour, time.Hour)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()

	unseen, err := second.Unseen(ctx, []string{id, "new-id"})
	require.NoError(t, err)
	require.Equal(t, []string{"new-id"}, unseen)
}

func TestOpenBoltRejectsLegacyV02Database(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "legacy.db")

	db, err := bolt.Open(path, 0o600, nil)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		_, bErr := tx.CreateBucketIfNotExists([]byte("articles"))
		return bErr
	}))
	require.NoError(t, db.Close())

	_, err = state.OpenBolt(path, time.Hour, time.Hour)
	require.Error(t, err)
	require.ErrorContains(t, err, "legacy")
}

func TestBoltOutboxLifecycleAndHTTPCache(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := openTestBolt(t, time.Hour, time.Hour)

	now := time.Now().UTC()
	id1 := news.ID("https://example.com/1")
	id2 := news.ID("https://example.com/2")

	require.NoError(t, store.Commit(ctx, state.CommitBatch{
		SeenIDs: []string{id1, id2},
		FailedEntries: []state.OutboxEntry{
			{
				ArticleID:     id1,
				SinkID:        "webhook",
				Payload:       []byte(`{"id":"1"}`),
				Attempts:      1,
				NextAttemptAt: now.Add(-time.Second),
				ExpiresAt:     now.Add(time.Hour),
				CreatedAt:     now,
			},
			{
				ArticleID:     id2,
				SinkID:        "sqs",
				Payload:       []byte(`{"id":"2"}`),
				Attempts:      1,
				NextAttemptAt: now.Add(time.Minute),
				ExpiresAt:     now.Add(time.Hour),
				CreatedAt:     now,
			},
		},
	}))

	due, err := store.DueOutbox(ctx, now, 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	require.Equal(t, id1, due[0].ArticleID)
	require.Equal(t, "webhook", due[0].SinkID)
	require.Equal(t, []byte(`{"id":"1"}`), due[0].Payload)

	// Mark id1 delivered and drop id2; outbox becomes empty.
	require.NoError(t, store.ApplyOutbox(ctx, state.OutboxUpdate{
		Delivered: []state.OutboxKey{{ArticleID: id1, SinkID: "webhook"}},
		Drop:      []state.OutboxKey{{ArticleID: id2, SinkID: "sqs"}},
	}))

	due, err = store.DueOutbox(ctx, now.Add(2*time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, due)

	// Reschedule path updates attempt count and timestamp.
	require.NoError(t, store.Commit(ctx, state.CommitBatch{
		FailedEntries: []state.OutboxEntry{
			{
				ArticleID:     id1,
				SinkID:        "webhook",
				Payload:       []byte(`{"id":"1"}`),
				Attempts:      1,
				NextAttemptAt: now.Add(-time.Second),
				ExpiresAt:     now.Add(time.Hour),
				CreatedAt:     now,
			},
		},
	}))
	require.NoError(t, store.ApplyOutbox(ctx, state.OutboxUpdate{
		Reschedule: []state.OutboxEntry{
			{
				ArticleID:     id1,
				SinkID:        "webhook",
				Payload:       []byte(`{"id":"1"}`),
				Attempts:      2,
				NextAttemptAt: now.Add(5 * time.Minute),
				ExpiresAt:     now.Add(time.Hour),
				CreatedAt:     now,
			},
		},
	}))

	dueNow, err := store.DueOutbox(ctx, now, 10)
	require.NoError(t, err)
	require.Empty(t, dueNow)

	dueLater, err := store.DueOutbox(ctx, now.Add(6*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, dueLater, 1)
	require.Equal(t, 2, dueLater[0].Attempts)

	// HTTPCache miss -> nil, nil; put -> get round-trip.
	miss, err := store.GetHTTPCache(ctx, "thehindu")
	require.NoError(t, err)
	require.Nil(t, miss)

	wantCache := state.HTTPCache{
		ETag:          `"v1"`,
		LastModified:  "Sun, 06 Sep 2026 04:00:00 GMT",
		ChildLastMods: map[string]int64{"https://thehindu.com/c1.xml": 12345},
	}
	require.NoError(t, store.PutHTTPCache(ctx, "thehindu", wantCache))

	gotCache, err := store.GetHTTPCache(ctx, "thehindu")
	require.NoError(t, err)
	require.NotNil(t, gotCache)
	require.Equal(t, wantCache, *gotCache)
}

func TestBoltConcurrentUseReadyAndCancellation(t *testing.T) {
	t.Parallel()

	store := openTestBolt(t, time.Hour, time.Hour)
	require.NoError(t, store.Ready(t.Context()))

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids := make([]string, 30)
			for i := range ids {
				ids[i] = news.ID(fmt.Sprintf("https://example.com/%d/%d", worker, i))
			}
			require.NoError(t, store.Commit(t.Context(), state.CommitBatch{SeenIDs: ids}))
			_, err := store.Unseen(t.Context(), ids)
			require.NoError(t, err)
		}()
	}
	wg.Wait()

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := store.Unseen(cancelled, []string{"a"})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, store.Commit(cancelled, state.CommitBatch{SeenIDs: []string{"a"}}), context.Canceled)
}

func TestOpenBoltRejectsBlankPathAndNonePassesThrough(t *testing.T) {
	t.Parallel()

	_, err := state.OpenBolt("", time.Hour, time.Hour)
	require.Error(t, err)

	ctx := t.Context()
	var none state.None

	unseen, err := none.Unseen(ctx, []string{"a", "b"})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, unseen)
	require.NoError(t, none.Commit(ctx, state.CommitBatch{SeenIDs: []string{"a"}}))

	due, err := none.DueOutbox(ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Nil(t, due)

	require.NoError(t, none.ApplyOutbox(ctx, state.OutboxUpdate{}))

	hc, err := none.GetHTTPCache(ctx, "s")
	require.NoError(t, err)
	require.Nil(t, hc)

	require.NoError(t, none.PutHTTPCache(ctx, "s", state.HTTPCache{ETag: "x"}))
	require.NoError(t, none.Ready(ctx))
	require.NoError(t, none.Close())
}
