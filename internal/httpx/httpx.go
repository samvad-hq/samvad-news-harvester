// Package httpx wraps net/http with response body caps, streaming body access,
// conditional request headers, SSRF guards, per-host rate limiting, and
// per-client proxy isolation.
package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

func stripUserinfo(u *url.URL) string {
	stripped := *u
	stripped.User = nil
	return stripped.String()
}

// DefaultMaxBodyBytes bounds a response body. The largest configured
// sitemap is about 2.5 MB, so 8 MiB leaves headroom while refusing unbounded reads.
const DefaultMaxBodyBytes int64 = 8 << 20

const (
	maxRedirects  = 10
	maxRetryAfter = 30 * time.Second
)

// Response is a fully buffered HTTP response produced by Client.Get.
type Response struct {
	// Status is the HTTP status code. Non-2xx statuses are returned here.
	Status int
	// Body holds at most MaxBodyBytes of the response.
	Body []byte
	// Truncated reports whether the response exceeded MaxBodyBytes.
	Truncated bool
	// ETag and LastModified carry HTTP cache validators.
	ETag         string
	LastModified string
	// ContentType carries the response Content-Type header.
	ContentType string
	// RetryAfter carries a bounded Retry-After hint when present.
	RetryAfter time.Duration
}

// RequestOptions configures headers and conditional validators for Stream.
type RequestOptions struct {
	Headers         http.Header
	IfNoneMatch     string
	IfModifiedSince string
}

// StreamResponse exposes a bounded, streaming HTTP response inside Client.Stream.
type StreamResponse struct {
	Status       int
	Body         io.Reader
	ETag         string
	LastModified string
	ContentType  string
	Uncompressed bool
	RetryAfter   time.Duration
	truncated    *atomic.Bool
}

// Truncated reports whether the stream hit the configured max body byte cap.
func (r *StreamResponse) Truncated() bool {
	if r == nil || r.truncated == nil {
		return false
	}
	return r.truncated.Load()
}

// Client performs SSRF-guarded, capped HTTP GET requests.
type Client struct {
	hc       *http.Client
	maxBody  int64
	guarded  bool
	proxied  bool
	urlGuard *urlGuard
}

// Option configures a Client.
type Option func(*clientConfig) error

type clientConfig struct {
	proxy               *url.URL
	maxBody             int64
	maxIdleConnsPerHost int
	allowPrivate        bool
}

// WithMaxBodyBytes caps how much of a response body is read. A value of zero
// or less keeps the default.
func WithMaxBodyBytes(n int64) Option {
	return func(c *clientConfig) error {
		if n > 0 {
			if n > math.MaxInt64-1 {
				n = math.MaxInt64 - 1
			}
			c.maxBody = n
		}
		return nil
	}
}

// WithMaxIdleConnsPerHost sets the transport's per-host idle connection pool size.
func WithMaxIdleConnsPerHost(n int) Option {
	return func(c *clientConfig) error {
		if n > 0 {
			c.maxIdleConnsPerHost = n
		}
		return nil
	}
}

// WithProxy routes this client's requests through rawURL without affecting
// process-wide environment variables. A blank rawURL is a no-op.
func WithProxy(rawURL string) Option {
	return func(c *clientConfig) error {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return nil
		}

		u, err := url.Parse(rawURL)
		if err != nil {
			// Unwrap *url.Error rather than wrapping it directly because
			// (*url.Error).Error includes the raw URL with any user:pass.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				return fmt.Errorf("httpx: parse proxy url: %w", uerr.Err)
			}
			return errors.New("httpx: parse proxy url: invalid url")
		}
		if u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("httpx: proxy url %q must include a scheme and host", stripUserinfo(u))
		}

		c.proxy = u
		return nil
	}
}

// WithPrivateNetworksAllowed disables the SSRF guard against loopback, private,
// link-local, CGNAT, multicast, broadcast, and unspecified destinations. Tests
// targeting local httptest servers must opt in explicitly.
func WithPrivateNetworksAllowed() Option {
	return func(c *clientConfig) error {
		c.allowPrivate = true
		return nil
	}
}

// New builds a Client with the given per-request timeout.
func New(timeout time.Duration, opts ...Option) (*Client, error) {
	cfg := clientConfig{
		maxBody:             DefaultMaxBodyBytes,
		maxIdleConnsPerHost: 32,
	}
	for _, opt := range opts {
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}

	dialer := guardedDialer(cfg)
	transport := &http.Transport{
		Proxy:               http.ProxyURL(cfg.proxy),
		DialContext:         dialer.dialContext,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: cfg.maxIdleConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}

	client := &Client{
		maxBody:  cfg.maxBody,
		guarded:  !cfg.allowPrivate,
		proxied:  cfg.proxy != nil,
		urlGuard: newURLGuard(),
	}

	hc := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("stopped after 10 redirects")
			}
			return client.checkTarget(req.Context(), req.URL)
		},
	}
	client.hc = hc

	return client, nil
}

func (c *Client) checkTarget(ctx context.Context, u *url.URL) error {
	if !c.guarded {
		return nil
	}
	if c.proxied {
		if c.urlGuard == nil {
			return nil
		}
		return c.urlGuard.check(ctx, u)
	}
	return guardLiteralIP(u)
}

// Stream performs a GET request, enforces the body cap, passes the bounded
// response stream to fn, and closes the underlying response body when fn returns.
func (c *Client) Stream(ctx context.Context, rawURL string, opts RequestOptions, fn func(*StreamResponse) error) error {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("httpx: parse url %q: %w", rawURL, err)
	}

	if err := c.checkTarget(ctx, parsedURL); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("httpx: build request: %w", err)
	}

	for k, vals := range opts.Headers {
		if len(vals) > 0 {
			req.Header[k] = slices.Clone(vals)
		}
	}
	if opts.IfNoneMatch != "" {
		req.Header.Set("If-None-Match", opts.IfNoneMatch)
	}
	if opts.IfModifiedSince != "" {
		req.Header.Set("If-Modified-Since", opts.IfModifiedSince)
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("httpx: get %s: %w", rawURL, err)
	}
	defer func() {
		_ = resp.Body.Close() // caller has finished consuming or aborted the stream
	}()

	truncated := &atomic.Bool{}
	body := &cappedBody{
		rc:        resp.Body,
		maxBytes:  c.maxBody,
		truncated: truncated,
	}

	sr := &StreamResponse{
		Status:       resp.StatusCode,
		Body:         body,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		ContentType:  resp.Header.Get("Content-Type"),
		Uncompressed: resp.Uncompressed,
		RetryAfter:   parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		truncated:    truncated,
	}

	return fn(sr)
}

// Get performs a buffered GET up to MaxBodyBytes.
func (c *Client) Get(ctx context.Context, rawURL string, headers map[string]string) (*Response, error) {
	var hdr http.Header
	if len(headers) > 0 {
		hdr = make(http.Header, len(headers))
		for k, v := range headers {
			hdr.Set(k, v)
		}
	}

	var out *Response
	err := c.Stream(ctx, rawURL, RequestOptions{Headers: hdr}, func(sr *StreamResponse) error {
		body, err := io.ReadAll(sr.Body)
		if err != nil {
			return fmt.Errorf("httpx: read body from %s: %w", rawURL, err)
		}

		out = &Response{
			Status:       sr.Status,
			Body:         body,
			Truncated:    sr.Truncated(),
			ETag:         sr.ETag,
			LastModified: sr.LastModified,
			ContentType:  sr.ContentType,
			RetryAfter:   sr.RetryAfter,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

type cappedBody struct {
	rc        io.Reader
	maxBytes  int64
	read      int64
	truncated *atomic.Bool
	probeDone bool
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	if b.read >= b.maxBytes {
		if b.probeDone {
			return 0, io.EOF
		}
		b.probeDone = true

		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			b.truncated.Store(true)
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}

	remaining := b.maxBytes - b.read
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}

	n, err := b.rc.Read(p)
	b.read += int64(n)

	if errors.Is(err, io.EOF) {
		b.probeDone = true
	}

	return n, err
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}

	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return min(time.Duration(secs)*time.Second, maxRetryAfter)
	}

	if t, err := http.ParseTime(raw); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		return min(d, maxRetryAfter)
	}

	return 0
}
