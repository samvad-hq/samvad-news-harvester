package httpx

import (
	"strings"
	"sync"
	"time"
)

// ProxyCache hands out one Client per proxy URL. A blank URL yields the shared
// direct client. Clients are built on first use and reused. Safe for concurrent use.
type ProxyCache struct {
	timeout time.Duration
	maxBody int64
	opts    []Option
	direct  *Client

	mu      sync.RWMutex
	byProxy map[string]*Client
}

// NewProxyCache returns a cache whose clients share timeout, body cap, and opts.
func NewProxyCache(timeout time.Duration, maxBody int64, opts ...Option) *ProxyCache {
	direct, err := New(timeout, append([]Option{WithMaxBodyBytes(maxBody)}, opts...)...)
	if err != nil {
		// New only fails on a malformed proxy, and there is none here.
		panic("httpx: building the direct client cannot fail: " + err.Error())
	}

	return &ProxyCache{
		timeout: timeout,
		maxBody: maxBody,
		opts:    opts,
		direct:  direct,
		byProxy: make(map[string]*Client),
	}
}

// For returns the client for proxyURL: the shared direct client when blank, or
// a cached per-proxy client otherwise.
func (c *ProxyCache) For(proxyURL string) (*Client, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return c.direct, nil
	}

	c.mu.RLock()
	cl, ok := c.byProxy[proxyURL]
	c.mu.RUnlock()
	if ok {
		return cl, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if cl, ok := c.byProxy[proxyURL]; ok {
		return cl, nil
	}

	opts := append([]Option{WithMaxBodyBytes(c.maxBody), WithProxy(proxyURL)}, c.opts...)
	cl, err := New(c.timeout, opts...)
	if err != nil {
		return nil, err
	}

	c.byProxy[proxyURL] = cl
	return cl, nil
}
