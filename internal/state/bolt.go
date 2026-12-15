package state

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	bolt "go.etcd.io/bbolt"
)

const (
	metaBucket      = "meta"
	seenBucket      = "seen"
	outboxBucket    = "outbox"
	httpCacheBucket = "http_cache"
	legacyBucket    = "articles"

	schemaVersionKey = "schema_version"
	schemaVersionVal = "2"
	expiryLength     = 8
)

// Bolt stores seen IDs, outbox entries, and HTTP cache validators in bbolt.
//
// Reads never trigger sweeps. A dedicated background loop runs Cleanup so read
// transactions never contend for bbolt's single writer lock.
type Bolt struct {
	db              *bolt.DB
	ttl             time.Duration
	cleanupInterval time.Duration
}

// OpenBolt opens or creates the bbolt state store at path. It rejects legacy
// v0.2 databases so old hex-keyed data is never silently misread.
func OpenBolt(path string, ttl, cleanupInterval time.Duration) (*Bolt, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("state: bolt store requires a path")
	}

	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("state: create directory for %s: %w", path, err)
		}
	}

	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("state: open %s: %w", path, err)
	}

	if err := initBoltSchema(db, path); err != nil {
		_ = db.Close() // best effort cleanup after failed schema check
		return nil, err
	}

	return &Bolt{
		db:              db,
		ttl:             ttl,
		cleanupInterval: cleanupInterval,
	}, nil
}

func initBoltSchema(db *bolt.DB, path string) error {
	return db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket([]byte(metaBucket))
		if meta == nil && tx.Bucket([]byte(legacyBucket)) != nil {
			return fmt.Errorf("state: bolt store at %s uses legacy schema (delete it or set a new STATE_PATH)", path)
		}

		if meta != nil {
			if got := string(meta.Get([]byte(schemaVersionKey))); got != "" && got != schemaVersionVal {
				return fmt.Errorf("state: bolt store at %s has unsupported schema version %q", path, got)
			}
		}

		for _, name := range []string{metaBucket, seenBucket, outboxBucket, httpCacheBucket} {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return fmt.Errorf("state: create bucket %s: %w", name, err)
			}
		}

		return tx.Bucket([]byte(metaBucket)).Put([]byte(schemaVersionKey), []byte(schemaVersionVal))
	})
}

// Close releases the underlying database.
func (b *Bolt) Close() error {
	return b.db.Close()
}

// Ready verifies that the store is open and its schema metadata exists.
func (b *Bolt) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	return b.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte(metaBucket)) == nil {
			return errors.New("state: bolt meta bucket missing")
		}
		return nil
	})
}

// Unseen returns unique IDs from ids that have not been marked seen or whose
// entries have expired, preserving input order.
func (b *Bolt) Unseen(ctx context.Context, ids []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	unique := dedupePreserveOrder(ids)
	if len(unique) == 0 {
		return nil, nil
	}

	now := time.Now()
	out := make([]string, 0, len(unique))

	err := b.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(seenBucket))
		if bucket == nil {
			return errors.New("state: seen bucket is missing")
		}

		for _, id := range unique {
			raw := bucket.Get(boltSeenKey(id))
			if expiry, ok := decodeExpiry(raw); ok && expiry.After(now) {
				continue
			}
			out = append(out, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// Commit writes outbox failures and seen IDs atomically in one transaction.
func (b *Bolt) Commit(ctx context.Context, batch CommitBatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(batch.SeenIDs) == 0 && len(batch.FailedEntries) == 0 {
		return nil
	}

	expiry := make([]byte, expiryLength)
	binary.BigEndian.PutUint64(expiry, uint64(time.Now().Add(b.ttl).Unix())) //nolint:gosec // unix seconds fit

	return b.db.Update(func(tx *bolt.Tx) error {
		outbox := tx.Bucket([]byte(outboxBucket))
		seen := tx.Bucket([]byte(seenBucket))
		if outbox == nil || seen == nil {
			return errors.New("state: required bolt buckets missing")
		}

		for _, entry := range batch.FailedEntries {
			encoded, err := json.Marshal(entry)
			if err != nil {
				return fmt.Errorf("state: marshal outbox entry %s/%s: %w", entry.SinkID, entry.ArticleID, err)
			}
			if err := outbox.Put(boltOutboxKey(entry.SinkID, entry.ArticleID), encoded); err != nil {
				return fmt.Errorf("state: put outbox %s/%s: %w", entry.SinkID, entry.ArticleID, err)
			}
		}

		for _, id := range batch.SeenIDs {
			if id == "" {
				continue
			}
			if err := seen.Put(boltSeenKey(id), expiry); err != nil {
				return fmt.Errorf("state: put seen %s: %w", id, err)
			}
		}

		return nil
	})
}

// DueOutbox returns outbox entries whose NextAttemptAt is at or before now,
// bounded to limit when limit is positive.
func (b *Bolt) DueOutbox(ctx context.Context, now time.Time, limit int) ([]OutboxEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var due []OutboxEntry

	err := b.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(outboxBucket))
		if bucket == nil {
			return errors.New("state: outbox bucket is missing")
		}

		cursor := bucket.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			var entry OutboxEntry
			if err := json.Unmarshal(v, &entry); err != nil {
				return fmt.Errorf("state: decode outbox entry: %w", err)
			}
			if entry.NextAttemptAt.After(now) {
				continue
			}
			due = append(due, entry)
			if limit > 0 && len(due) >= limit {
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return due, nil
}

// ApplyOutbox removes delivered or dropped items and persists rescheduled retries
// in a single transaction.
func (b *Bolt) ApplyOutbox(ctx context.Context, upd OutboxUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(upd.Delivered) == 0 && len(upd.Drop) == 0 && len(upd.Reschedule) == 0 {
		return nil
	}

	return b.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(outboxBucket))
		if bucket == nil {
			return errors.New("state: outbox bucket is missing")
		}

		for _, k := range upd.Delivered {
			if err := bucket.Delete(boltOutboxKey(k.SinkID, k.ArticleID)); err != nil {
				return fmt.Errorf("state: delete outbox %s/%s: %w", k.SinkID, k.ArticleID, err)
			}
		}

		for _, k := range upd.Drop {
			if err := bucket.Delete(boltOutboxKey(k.SinkID, k.ArticleID)); err != nil {
				return fmt.Errorf("state: drop outbox %s/%s: %w", k.SinkID, k.ArticleID, err)
			}
		}

		for _, entry := range upd.Reschedule {
			encoded, err := json.Marshal(entry)
			if err != nil {
				return fmt.Errorf("state: marshal rescheduled outbox %s/%s: %w", entry.SinkID, entry.ArticleID, err)
			}
			if err := bucket.Put(boltOutboxKey(entry.SinkID, entry.ArticleID), encoded); err != nil {
				return fmt.Errorf("state: update outbox %s/%s: %w", entry.SinkID, entry.ArticleID, err)
			}
		}

		return nil
	})
}

// GetHTTPCache loads cached conditional validators for sourceID. Returns nil
// without error when no entry exists.
func (b *Bolt) GetHTTPCache(ctx context.Context, sourceID string) (*HTTPCache, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var out *HTTPCache
	err := b.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(httpCacheBucket))
		if bucket == nil {
			return errors.New("state: http_cache bucket is missing")
		}

		raw := bucket.Get([]byte(sourceID))
		if len(raw) == 0 {
			return nil
		}

		var cache HTTPCache
		if err := json.Unmarshal(raw, &cache); err != nil {
			return fmt.Errorf("state: decode http cache for %s: %w", sourceID, err)
		}
		out = &cache
		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// PutHTTPCache stores conditional HTTP validators for sourceID.
func (b *Bolt) PutHTTPCache(ctx context.Context, sourceID string, cache HTTPCache) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	encoded, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("state: encode http cache for %s: %w", sourceID, err)
	}

	return b.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(httpCacheBucket))
		if bucket == nil {
			return errors.New("state: http_cache bucket is missing")
		}
		return bucket.Put([]byte(sourceID), encoded)
	})
}

// Cleanup deletes expired seen entries and returns the count removed.
func (b *Bolt) Cleanup(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	now := time.Now()
	removed := 0

	err := b.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(seenBucket))
		if bucket == nil {
			return errors.New("state: seen bucket is missing")
		}

		cursor := bucket.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			expiry, ok := decodeExpiry(v)
			if ok && expiry.After(now) {
				continue
			}
			if err := cursor.Delete(); err != nil {
				return err
			}
			removed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	return removed, nil
}

// RunCleanup periodically sweeps expired seen keys until ctx cancels.
func (b *Bolt) RunCleanup(ctx context.Context, log *slog.Logger) {
	if b.cleanupInterval <= 0 {
		return
	}
	if log == nil {
		log = slog.Default()
	}

	ticker := time.NewTicker(b.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := b.Cleanup(ctx)
			if err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "bolt cleanup failed", "err", err)
				continue
			}
			if removed > 0 {
				log.DebugContext(ctx, "bolt cleanup removed expired entries", "removed", removed)
			}
		}
	}
}

// boltSeenKey encodes 64-char SHA-256 hex IDs as 33 compact bytes (0x01 +
// 32-byte digest) and non-hex test IDs with a 0x00 prefix to prevent collisions.
func boltSeenKey(id string) []byte {
	if digest, err := news.ParseID(id); err == nil {
		key := make([]byte, 1+len(digest))
		key[0] = 0x01
		copy(key[1:], digest[:])
		return key
	}

	key := make([]byte, 1+len(id))
	key[0] = 0x00
	copy(key[1:], id)
	return key
}

// boltOutboxKey encodes (sinkID, articleID) using a 2-byte length prefix so
// entries group cleanly by sinkID in B+tree order without separator collisions.
func boltOutboxKey(sinkID, articleID string) []byte {
	n := min(len(sinkID), 0xffff)
	key := make([]byte, 2+n+len(articleID))
	binary.BigEndian.PutUint16(key[:2], uint16(n)) //nolint:gosec // clamped to uint16 max
	copy(key[2:2+n], sinkID[:n])
	copy(key[2+n:], articleID)
	return key
}

func decodeExpiry(value []byte) (time.Time, bool) {
	if len(value) != expiryLength {
		return time.Time{}, false
	}

	unix := int64(binary.BigEndian.Uint64(value)) //nolint:gosec // written by Commit
	if unix <= 0 {
		return time.Time{}, false
	}

	return time.Unix(unix, 0), true
}
