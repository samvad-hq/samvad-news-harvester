package httpx

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const (
	maxTrackedHosts    = 4096
	defaultHostIdleTTL = time.Hour
)

type hostEntry struct {
	limiter      *rate.Limiter
	rps          rate.Limit
	lastUsedUnix atomic.Int64
	blockedUntil atomic.Int64
}

// HostLimiter paces outbound requests per host, enforces bounded 429 cooldowns,
// and evicts idle host entries to bound memory. Safe for concurrent use.
type HostLimiter struct {
	defaultRate rate.Limit
	burst       int

	mu     sync.RWMutex
	byHost map[string]*hostEntry
}

// NewHostLimiter returns a limiter allowing perHost requests per second to
// each host, with the given burst.
func NewHostLimiter(perHost rate.Limit, burst int) *HostLimiter {
	if burst < 1 {
		burst = 1
	}

	return &HostLimiter{
		defaultRate: perHost,
		burst:       burst,
		byHost:      make(map[string]*hostEntry),
	}
}

// Wait blocks until the host behind rawURL has budget or ctx is cancelled.
// Unparseable URLs pass through so the HTTP layer reports the syntax failure.
func (l *HostLimiter) Wait(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil //nolint:nilerr
	}

	return l.WaitHost(ctx, u.Hostname(), 0)
}

// WaitHost blocks until host has budget (at overrideRPS when positive, or the
// limiter default otherwise) and any active cooldown expires.
func (l *HostLimiter) WaitHost(ctx context.Context, host string, overrideRPS float64) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return nil
	}

	entry := l.entryFor(host, overrideRPS)
	now := time.Now()
	entry.lastUsedUnix.Store(now.UnixNano())

	if blocked := entry.blockedUntil.Load(); blocked > now.UnixNano() {
		waitDur := time.Duration(blocked - now.UnixNano())
		timer := time.NewTimer(waitDur)
		defer timer.Stop()

		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return entry.limiter.Wait(ctx)
}

// Cooldown pauses future waits against host for up to maxRetryAfter.
func (l *HostLimiter) Cooldown(host string, d time.Duration) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || d <= 0 {
		return
	}
	if d > maxRetryAfter {
		d = maxRetryAfter
	}

	entry := l.entryFor(host, 0)
	until := time.Now().Add(d).UnixNano()

	for {
		cur := entry.blockedUntil.Load()
		if until <= cur {
			return
		}
		if entry.blockedUntil.CompareAndSwap(cur, until) {
			return
		}
	}
}

// SweepIdle removes tracked hosts unused for at least maxIdle and returns how
// many entries were removed.
func (l *HostLimiter) SweepIdle(maxIdle time.Duration) int {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	removed := 0
	for host, entry := range l.byHost {
		last := time.Unix(0, entry.lastUsedUnix.Load())
		if now.Sub(last) >= maxIdle {
			delete(l.byHost, host)
			removed++
		}
	}

	return removed
}

func (l *HostLimiter) entryFor(host string, overrideRPS float64) *hostEntry {
	desiredRate := l.defaultRate
	if overrideRPS > 0 {
		desiredRate = rate.Limit(overrideRPS)
	}

	l.mu.RLock()
	entry, ok := l.byHost[host]
	l.mu.RUnlock()
	if ok && entry.rps == desiredRate {
		return entry
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if entry, ok := l.byHost[host]; ok {
		if entry.rps != desiredRate {
			entry.limiter.SetLimit(desiredRate)
			entry.rps = desiredRate
		}
		return entry
	}

	if len(l.byHost) >= maxTrackedHosts {
		now := time.Now()
		for h, e := range l.byHost {
			if now.Sub(time.Unix(0, e.lastUsedUnix.Load())) >= defaultHostIdleTTL {
				delete(l.byHost, h)
			}
		}
	}

	entry = &hostEntry{
		limiter: rate.NewLimiter(desiredRate, l.burst),
		rps:     desiredRate,
	}
	entry.lastUsedUnix.Store(time.Now().UnixNano())
	l.byHost[host] = entry

	return entry
}
