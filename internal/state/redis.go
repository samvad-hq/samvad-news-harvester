package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	redisSeenPrefix      = "samvad:v2:seen:"
	redisOutboxItemsKey  = "samvad:v2:outbox:items"
	redisOutboxDueKey    = "samvad:v2:outbox:due"
	redisHTTPCachePrefix = "samvad:v2:httpcache:"

	redisChunk      = 1000
	outboxPipeChunk = 500
	minCacheTTL     = 7 * 24 * time.Hour
)

// Redis stores seen IDs, outbox retries, and HTTP cache validators in Redis.
//
// Expiry of seen IDs is delegated to Redis key TTLs rather than a sweeper.
// Commit writes outbox failures before marking seen IDs so a crash mid-commit
// replays cleanly instead of silently losing failed sink deliveries.
type Redis struct {
	client *redis.Client
	ttl    time.Duration
}

// OpenRedis connects to Redis at rawURL and verifies connectivity via PING.
//
// Errors never include rawURL because Redis URLs routinely carry passwords.
func OpenRedis(ctx context.Context, rawURL string, ttl time.Duration) (*Redis, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("state: STATE_REDIS_URL is required for the redis backend")
	}
	if ttl <= 0 {
		return nil, errors.New("state: redis store requires a positive ttl")
	}

	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("state: STATE_REDIS_URL is not a valid redis url (expected redis://host:port or rediss://host:port)")
	}

	client := redis.NewClient(opts)
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close() // best effort cleanup after failed startup ping
		return nil, fmt.Errorf("state: redis at %s did not answer: %w", opts.Addr, err)
	}

	return &Redis{client: client, ttl: ttl}, nil
}

// Close releases the Redis connection pool.
func (r *Redis) Close() error {
	return r.client.Close()
}

// AddHook attaches a go-redis instrumentation or test hook.
func (r *Redis) AddHook(hook redis.Hook) {
	r.client.AddHook(hook)
}

// Ready checks live Redis connectivity via PING.
func (r *Redis) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.client.Ping(ctx).Err()
}

// Unseen returns unique IDs from ids not currently present in Redis, preserving
// input order. Commands are chunked to keep MGET payloads bounded.
func (r *Redis) Unseen(ctx context.Context, ids []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	unique := dedupePreserveOrder(ids)
	if len(unique) == 0 {
		return nil, nil
	}

	out := make([]string, 0, len(unique))
	for start := 0; start < len(unique); start += redisChunk {
		end := min(start+redisChunk, len(unique))
		chunk := unique[start:end]

		keys := make([]string, len(chunk))
		for i, id := range chunk {
			keys[i] = redisSeenPrefix + id
		}

		values, err := r.client.MGet(ctx, keys...).Result()
		if err != nil {
			return nil, fmt.Errorf("state: redis mget: %w", err)
		}

		for i, value := range values {
			if value == nil {
				out = append(out, chunk[i])
			}
		}
	}

	return out, nil
}

// Commit persists outbox failures first and only then marks seen IDs with TTL.
func (r *Redis) Commit(ctx context.Context, batch CommitBatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := r.writeOutbox(ctx, batch.FailedEntries); err != nil {
		return err
	}

	return r.markSeen(ctx, batch.SeenIDs)
}

func (r *Redis) writeOutbox(ctx context.Context, entries []OutboxEntry) error {
	if len(entries) == 0 {
		return nil
	}

	for start := 0; start < len(entries); start += outboxPipeChunk {
		end := min(start+outboxPipeChunk, len(entries))
		chunk := entries[start:end]

		pipe := r.client.TxPipeline()
		for _, entry := range chunk {
			encoded, err := json.Marshal(entry)
			if err != nil {
				return fmt.Errorf("state: marshal outbox entry %s/%s: %w", entry.SinkID, entry.ArticleID, err)
			}

			field := redisOutboxField(entry.SinkID, entry.ArticleID)
			pipe.HSet(ctx, redisOutboxItemsKey, field, encoded)
			pipe.ZAdd(ctx, redisOutboxDueKey, redis.Z{
				Score:  float64(entry.NextAttemptAt.UnixMilli()),
				Member: field,
			})
		}

		if _, err := pipe.Exec(ctx); err != nil {
			return fmt.Errorf("state: redis outbox commit: %w", err)
		}
	}

	return nil
}

func (r *Redis) markSeen(ctx context.Context, ids []string) error {
	unique := dedupePreserveOrder(ids)
	if len(unique) == 0 {
		return nil
	}

	for start := 0; start < len(unique); start += redisChunk {
		end := min(start+redisChunk, len(unique))
		chunk := unique[start:end]

		pipe := r.client.Pipeline()
		for _, id := range chunk {
			pipe.Set(ctx, redisSeenPrefix+id, "1", r.ttl)
		}

		if _, err := pipe.Exec(ctx); err != nil {
			return fmt.Errorf("state: redis seen mark: %w", err)
		}
	}

	return nil
}

// DueOutbox returns outbox entries due at or before now, bounded to limit when
// limit is positive.
func (r *Redis) DueOutbox(ctx context.Context, now time.Time, limit int) ([]OutboxEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	query := redis.ZRangeArgs{
		Key:     redisOutboxDueKey,
		Start:   "-inf",
		Stop:    now.UnixMilli(),
		ByScore: true,
	}
	if limit > 0 {
		query.Count = int64(limit)
	}

	fields, err := r.client.ZRangeArgs(ctx, query).Result()
	if err != nil {
		return nil, fmt.Errorf("state: redis outbox range: %w", err)
	}
	if len(fields) == 0 {
		return nil, nil
	}

	rawVals, err := r.client.HMGet(ctx, redisOutboxItemsKey, fields...).Result()
	if err != nil {
		return nil, fmt.Errorf("state: redis outbox hmget: %w", err)
	}

	due := make([]OutboxEntry, 0, len(rawVals))
	var stale []any

	for i, raw := range rawVals {
		if raw == nil {
			stale = append(stale, fields[i])
			continue
		}

		var entry OutboxEntry
		if err := decodeRedisJSON(raw, &entry); err != nil {
			return nil, fmt.Errorf("state: decode redis outbox %s: %w", fields[i], err)
		}
		due = append(due, entry)
	}

	if len(stale) > 0 {
		_ = r.client.ZRem(ctx, redisOutboxDueKey, stale...).Err() // best effort cleanup of orphaned score members
	}

	return due, nil
}

// ApplyOutbox deletes delivered or dropped outbox entries and updates rescheduled
// attempts and retry timestamps.
func (r *Redis) ApplyOutbox(ctx context.Context, upd OutboxUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(upd.Delivered) == 0 && len(upd.Drop) == 0 && len(upd.Reschedule) == 0 {
		return nil
	}

	pipe := r.client.TxPipeline()

	delCount := len(upd.Delivered) + len(upd.Drop)
	if delCount > 0 {
		delFields := make([]string, 0, delCount)
		delMembers := make([]any, 0, delCount)
		for _, k := range upd.Delivered {
			field := redisOutboxField(k.SinkID, k.ArticleID)
			delFields = append(delFields, field)
			delMembers = append(delMembers, field)
		}
		for _, k := range upd.Drop {
			field := redisOutboxField(k.SinkID, k.ArticleID)
			delFields = append(delFields, field)
			delMembers = append(delMembers, field)
		}

		pipe.HDel(ctx, redisOutboxItemsKey, delFields...)
		pipe.ZRem(ctx, redisOutboxDueKey, delMembers...)
	}

	for _, entry := range upd.Reschedule {
		encoded, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("state: marshal rescheduled outbox %s/%s: %w", entry.SinkID, entry.ArticleID, err)
		}

		field := redisOutboxField(entry.SinkID, entry.ArticleID)
		pipe.HSet(ctx, redisOutboxItemsKey, field, encoded)
		pipe.ZAdd(ctx, redisOutboxDueKey, redis.Z{
			Score:  float64(entry.NextAttemptAt.UnixMilli()),
			Member: field,
		})
	}

	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("state: redis apply outbox: %w", err)
	}

	return nil
}

// GetHTTPCache returns conditional HTTP validators for sourceID, or nil on miss.
func (r *Redis) GetHTTPCache(ctx context.Context, sourceID string) (*HTTPCache, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	raw, err := r.client.Get(ctx, redisHTTPCachePrefix+sourceID).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: redis get http cache %s: %w", sourceID, err)
	}

	var cache HTTPCache
	if err := json.Unmarshal(raw, &cache); err != nil {
		return nil, fmt.Errorf("state: decode redis http cache %s: %w", sourceID, err)
	}

	return &cache, nil
}

// PutHTTPCache persists conditional HTTP validators for sourceID.
func (r *Redis) PutHTTPCache(ctx context.Context, sourceID string, cache HTTPCache) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	encoded, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("state: encode http cache %s: %w", sourceID, err)
	}

	ttl := max(r.ttl, minCacheTTL)
	if err := r.client.Set(ctx, redisHTTPCachePrefix+sourceID, encoded, ttl).Err(); err != nil {
		return fmt.Errorf("state: redis put http cache %s: %w", sourceID, err)
	}

	return nil
}

func redisOutboxField(sinkID, articleID string) string {
	return url.PathEscape(sinkID) + ":" + articleID
}

func decodeRedisJSON(raw any, dst any) error {
	switch v := raw.(type) {
	case string:
		return json.Unmarshal([]byte(v), dst)
	case []byte:
		return json.Unmarshal(v, dst)
	default:
		return fmt.Errorf("unexpected redis value type %T", raw)
	}
}
