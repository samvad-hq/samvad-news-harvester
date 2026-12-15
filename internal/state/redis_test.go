package state_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
	"github.com/stretchr/testify/require"
)

func openTestRedis(t *testing.T, ttl time.Duration) (*state.Redis, *miniredis.Miniredis) {
	t.Helper()

	server := miniredis.RunT(t)
	store, err := state.OpenRedis(t.Context(), "redis://"+server.Addr(), ttl)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	return store, server
}

func TestRedisUnseenCommitAndExpiry(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, server := openTestRedis(t, time.Minute)

	idA := news.ID("https://example.com/a")
	idB := news.ID("https://example.com/b")

	unseen, err := store.Unseen(ctx, []string{idA, "c", idA, idB, "c"})
	require.NoError(t, err)
	require.Equal(t, []string{idA, "c", idB}, unseen)

	require.NoError(t, store.Commit(ctx, state.CommitBatch{SeenIDs: []string{idA, "c"}}))

	unseen, err = store.Unseen(ctx, []string{idA, "c", idB})
	require.NoError(t, err)
	require.Equal(t, []string{idB}, unseen)

	server.FastForward(2 * time.Minute)

	unseen, err = store.Unseen(ctx, []string{idA, "c"})
	require.NoError(t, err)
	require.Equal(t, []string{idA, "c"}, unseen, "expired entries must read as unseen")
}

func TestRedisHandlesBatchesLargerThanOneChunk(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, _ := openTestRedis(t, time.Hour)

	const total = 2500
	ids := make([]string, 0, total)
	for i := range total {
		ids = append(ids, fmt.Sprintf("id-%04d", i))
	}

	marked := make([]string, 0, total/2)
	for i := 0; i < total; i += 2 {
		marked = append(marked, ids[i])
	}
	require.NoError(t, store.Commit(ctx, state.CommitBatch{SeenIDs: marked}))

	unseen, err := store.Unseen(ctx, ids)
	require.NoError(t, err)
	require.Len(t, unseen, total/2)
	require.Equal(t, ids[1], unseen[0])
	require.Equal(t, ids[total-1], unseen[len(unseen)-1])
}

func TestRedisOutboxLifecycleAndHTTPCache(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, _ := openTestRedis(t, time.Hour)
	require.NoError(t, store.Ready(ctx))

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

	require.NoError(t, store.ApplyOutbox(ctx, state.OutboxUpdate{
		Delivered: []state.OutboxKey{{ArticleID: id1, SinkID: "webhook"}},
		Reschedule: []state.OutboxEntry{
			{
				ArticleID:     id2,
				SinkID:        "sqs",
				Payload:       []byte(`{"id":"2"}`),
				Attempts:      2,
				NextAttemptAt: now.Add(-time.Millisecond),
				ExpiresAt:     now.Add(time.Hour),
				CreatedAt:     now,
			},
		},
	}))

	due, err = store.DueOutbox(ctx, now, 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	require.Equal(t, id2, due[0].ArticleID)
	require.Equal(t, 2, due[0].Attempts)

	require.NoError(t, store.ApplyOutbox(ctx, state.OutboxUpdate{
		Drop: []state.OutboxKey{{ArticleID: id2, SinkID: "sqs"}},
	}))

	due, err = store.DueOutbox(ctx, now.Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, due)

	miss, err := store.GetHTTPCache(ctx, "thehindu")
	require.NoError(t, err)
	require.Nil(t, miss)

	want := state.HTTPCache{
		ETag:          `"v1"`,
		LastModified:  "Sun, 06 Sep 2026 04:00:00 GMT",
		ChildLastMods: map[string]int64{"https://thehindu.com/c1.xml": 12345},
	}
	require.NoError(t, store.PutHTTPCache(ctx, "thehindu", want))

	got, err := store.GetHTTPCache(ctx, "thehindu")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, want, *got)
}

type failSeenHook struct{}

func (failSeenHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (failSeenHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }

func (failSeenHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if cmd.Name() == "set" {
				return errors.New("injected seen write failure")
			}
		}
		return next(ctx, cmds)
	}
}

func TestRedisCommitWritesOutboxBeforeSeen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, _ := openTestRedis(t, time.Hour)
	store.AddHook(failSeenHook{})

	now := time.Now().UTC()
	id := news.ID("https://example.com/order-invariant")

	err := store.Commit(ctx, state.CommitBatch{
		SeenIDs: []string{id},
		FailedEntries: []state.OutboxEntry{
			{
				ArticleID:     id,
				SinkID:        "webhook",
				Payload:       []byte(`{"id":"1"}`),
				Attempts:      1,
				NextAttemptAt: now.Add(-time.Second),
				ExpiresAt:     now.Add(time.Hour),
				CreatedAt:     now,
			},
		},
	})
	require.ErrorContains(t, err, "injected seen write failure")

	// Because outbox committed first, the failed delivery is durably queued
	// and the article remains unseen rather than silently lost.
	due, dueErr := store.DueOutbox(ctx, now, 10)
	require.NoError(t, dueErr)
	require.Len(t, due, 1)

	unseen, uErr := store.Unseen(ctx, []string{id})
	require.NoError(t, uErr)
	require.Equal(t, []string{id}, unseen)
}

func TestRedisConcurrentUseAndValidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, _ := openTestRedis(t, time.Hour)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("id-%d", i)
			require.NoError(t, store.Commit(ctx, state.CommitBatch{SeenIDs: []string{id}}))
			_, err := store.Unseen(ctx, []string{id})
			require.NoError(t, err)
		}()
	}
	wg.Wait()

	_, err := state.OpenRedis(ctx, "   ", time.Hour)
	require.Error(t, err)

	const secret = "sup3rs3cret"
	_, err = state.OpenRedis(ctx, "not-a-url://user:"+secret+"@host:6379", time.Hour)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	require.Contains(t, err.Error(), "STATE_REDIS_URL")

	deadServer := miniredis.RunT(t)
	addr := deadServer.Addr()
	deadServer.Close()

	_, err = state.OpenRedis(ctx, "redis://"+addr, time.Hour)
	require.Error(t, err)

	// Verify Ready detects a closed Redis server.
	live, liveSrv := openTestRedis(t, time.Hour)
	liveSrv.Close()
	readyErr := live.Ready(ctx)
	var netErr *net.OpError
	if readyErr == nil && !errors.As(readyErr, &netErr) {
		t.Fatal("expected Ready to fail after Redis server closed")
	}
}
