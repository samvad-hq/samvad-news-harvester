package source

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/samvad-hq/samvad-news-harvester/internal/httpx"
	"github.com/samvad-hq/samvad-news-harvester/internal/news"
	"golang.org/x/sync/errgroup"
)

const (
	maxIndexDepth           = 4
	maxIndexChildren        = 200
	maxURLsPerSitemap       = 5000
	defaultIndexConcurrency = 4
	maxSnippetBytes         = 256
)

// HTTPCache holds conditional HTTP validators and sitemap index child
// lastmod timestamps for a single source across crawls.
type HTTPCache struct {
	ETag          string
	LastModified  string
	ChildLastMods map[string]int64
}

// FetchResult holds the parsed articles, staged cache validators (which callers
// should persist only after downstream state commits), and cache statistics.
type FetchResult struct {
	Articles     []news.Article
	Cache        HTTPCache
	NotModified  bool
	LastModSkips int
}

// Option configures Sitemap fetcher behavior.
type Option func(*Sitemap)

// WithIndexConcurrency sets how many sitemap index children are fetched at once.
func WithIndexConcurrency(n int) Option {
	return func(s *Sitemap) {
		if n > 0 {
			s.indexConcurrency = n
		}
	}
}

// WithHostLimiter attaches a shared rate limiter for sitemap and index requests.
func WithHostLimiter(limiter *httpx.HostLimiter) Option {
	return func(s *Sitemap) {
		s.limiter = limiter
	}
}

// WithMaxDecompressedBytes caps decompressed bytes read from .xml.gz sitemaps.
func WithMaxDecompressedBytes(n int64) Option {
	return func(s *Sitemap) {
		if n > 0 {
			s.maxDecompressedBytes = n
		}
	}
}

// Sitemap fetches news sitemaps using single-pass XML streaming, bounded gzip
// decompression, conditional HTTP headers, and concurrent index child fetching.
type Sitemap struct {
	clients              *httpx.ProxyCache
	log                  *slog.Logger
	limiter              *httpx.HostLimiter
	indexConcurrency     int
	maxDecompressedBytes int64
}

// NewSitemap returns a sitemap fetcher using clients and optional settings.
func NewSitemap(clients *httpx.ProxyCache, log *slog.Logger, opts ...Option) *Sitemap {
	if log == nil {
		log = slog.Default()
	}

	s := &Sitemap{
		clients:              clients,
		log:                  log,
		indexConcurrency:     defaultIndexConcurrency,
		maxDecompressedBytes: httpx.DefaultMaxBodyBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	return s
}

// Fetch returns the articles listed by the source's sitemap without caching.
func (s *Sitemap) Fetch(ctx context.Context, src Config) ([]news.Article, error) {
	res, err := s.FetchCached(ctx, src, nil)
	if err != nil {
		return nil, err
	}
	return res.Articles, nil
}

// FetchCached fetches src using optional conditional validators from prev and
// stages updated validators on success.
func (s *Sitemap) FetchCached(ctx context.Context, src Config, prev *HTTPCache) (FetchResult, error) {
	if src.Type != TypeNewsSitemap {
		return FetchResult{}, fmt.Errorf("source %s: sitemap fetcher cannot handle type %q", src.ID, src.Type)
	}

	client, err := s.clients.For(src.Proxy)
	if err != nil {
		return FetchResult{}, fmt.Errorf("source %s: %w", src.ID, err)
	}

	state := &crawlState{
		client:  client,
		src:     src,
		headers: src.Headers.HTTPHeader(),
		prev:    prev,
		visited: make(map[string]struct{}),
	}

	outcome, err := s.collect(ctx, state, src.URL, 0, true)
	if err != nil {
		return FetchResult{}, err
	}
	if outcome.notModified {
		return FetchResult{
			Cache:       cloneHTTPCache(prev),
			NotModified: true,
		}, nil
	}

	return FetchResult{
		Articles:     s.build(src, outcome.entries),
		Cache:        outcome.cache,
		LastModSkips: outcome.lastModSkips,
	}, nil
}

type crawlState struct {
	client  *httpx.Client
	src     Config
	headers http.Header
	prev    *HTTPCache

	mu      sync.Mutex
	visited map[string]struct{}
}

func (c *crawlState) markVisited(rawURL string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, seen := c.visited[rawURL]; seen {
		return false
	}
	c.visited[rawURL] = struct{}{}
	return true
}

type collectOutcome struct {
	entries      []urlEntry
	cache        HTTPCache
	notModified  bool
	lastModSkips int
}

func (s *Sitemap) collect(ctx context.Context, state *crawlState, rawURL string, depth int, isRoot bool) (collectOutcome, error) {
	if depth > maxIndexDepth {
		s.log.WarnContext(ctx, "sitemap index nested deeper than the limit",
			"source", state.src.ID, "url", rawURL, "max_depth", maxIndexDepth)
		return collectOutcome{}, nil
	}
	if !state.markVisited(rawURL) {
		return collectOutcome{}, nil
	}

	var opts httpx.RequestOptions
	opts.Headers = state.headers
	if isRoot && state.prev != nil {
		opts.IfNoneMatch = state.prev.ETag
		opts.IfModifiedSince = state.prev.LastModified
	}

	doc, validators, notModified, err := s.fetchAndDecode(ctx, state, rawURL, opts)
	if err != nil {
		return collectOutcome{}, err
	}
	if notModified {
		return collectOutcome{notModified: true}, nil
	}

	switch doc.kind {
	case kindURLSet:
		if doc.urlsTruncated {
			s.log.WarnContext(ctx, "sitemap document exceeds the per-document url cap and was truncated",
				"source", state.src.ID, "url", rawURL, "max_urls", maxURLsPerSitemap)
		}
		return collectOutcome{
			entries: doc.urls,
			cache:   validators,
		}, nil

	case kindIndex:
		return s.collectIndex(ctx, state, rawURL, doc.children, doc.childrenTruncated, validators, depth)

	default:
		return collectOutcome{}, fmt.Errorf("source %s: %s is not a sitemap: root element is <%s>", state.src.ID, rawURL, doc.root)
	}
}

func (s *Sitemap) collectIndex(
	ctx context.Context,
	state *crawlState,
	rawURL string,
	children []indexEntry,
	truncated bool,
	rootValidators HTTPCache,
	depth int,
) (collectOutcome, error) {
	if truncated {
		s.log.WarnContext(ctx, "sitemap index exceeds the child fan-out limit and was truncated",
			"source", state.src.ID, "url", rawURL, "max_children", maxIndexChildren)
	}

	indexHost := hostname(rawURL)
	nextChildMods := make(map[string]int64, len(children))

	type fetchTarget struct {
		entry indexEntry
	}

	var toFetch []fetchTarget
	skips := 0
	mismatched := 0

	for _, child := range children {
		childHost := hostname(child.Loc)
		if indexHost != "" && childHost != "" && !sameRegistrableHost(indexHost, childHost) {
			s.log.WarnContext(ctx, "skipping sitemap index child on a different host than the index",
				"source", state.src.ID, "index_host", indexHost, "child_host", childHost, "child", child.Loc)
			mismatched++
			continue
		}

		if state.prev != nil && !child.LastMod.IsZero() && state.prev.ChildLastMods != nil {
			if prevMod, ok := state.prev.ChildLastMods[child.Loc]; ok && child.LastMod.UnixNano() <= prevMod {
				nextChildMods[child.Loc] = prevMod
				skips++
				continue
			}
		}

		toFetch = append(toFetch, fetchTarget{entry: child})
	}

	type childResult struct {
		entries []urlEntry
		err     error
	}

	results := make([]childResult, len(toFetch))
	var g errgroup.Group
	g.SetLimit(s.indexConcurrency)

	for i, target := range toFetch {
		if ctx.Err() != nil {
			results[i] = childResult{err: ctx.Err()}
			continue
		}

		g.Go(func() error {
			res, err := s.collect(ctx, state, target.entry.Loc, depth+1, false)
			results[i] = childResult{entries: res.entries, err: err}
			return nil
		})
	}
	// Goroutines store errors per slot rather than cancelling sibling children.
	_ = g.Wait()

	var all []urlEntry
	failedFetch := 0

	for i, res := range results {
		if res.err != nil {
			s.log.WarnContext(ctx, "skipping sitemap index child that failed to fetch",
				"source", state.src.ID, "index", rawURL, "child", toFetch[i].entry.Loc, "error", res.err)
			failedFetch++
			continue
		}

		if !toFetch[i].entry.LastMod.IsZero() {
			nextChildMods[toFetch[i].entry.Loc] = toFetch[i].entry.LastMod.UnixNano()
		}
		all = append(all, res.entries...)
	}

	if len(toFetch) > 0 && failedFetch == len(toFetch) {
		return collectOutcome{}, fmt.Errorf("source %s: all %d attempted children of sitemap index %s failed",
			state.src.ID, failedFetch, rawURL)
	}
	if len(children) > 0 && mismatched == len(children) {
		return collectOutcome{}, fmt.Errorf("source %s: all %d children of sitemap index %s failed host validation",
			state.src.ID, mismatched, rawURL)
	}

	// Only stage root ETag/LastModified when every attempted child succeeded so a
	// failed child is retried on the next crawl instead of hidden by a 304.
	var stagedCache HTTPCache
	if failedFetch == 0 && mismatched == 0 {
		stagedCache = rootValidators
		stagedCache.ChildLastMods = nextChildMods
	} else if state.prev != nil {
		stagedCache = cloneHTTPCache(state.prev)
		stagedCache.ChildLastMods = nextChildMods
	}

	return collectOutcome{
		entries:      all,
		cache:        stagedCache,
		lastModSkips: skips,
	}, nil
}

func (s *Sitemap) fetchAndDecode(
	ctx context.Context,
	state *crawlState,
	rawURL string,
	opts httpx.RequestOptions,
) (parsedDocument, HTTPCache, bool, error) {
	if s.limiter != nil {
		if err := s.limiter.WaitHost(ctx, hostname(rawURL), state.src.PerHostRPS); err != nil {
			return parsedDocument{}, HTTPCache{}, false, fmt.Errorf("source %s: rate wait %s: %w", state.src.ID, rawURL, err)
		}
	}

	var (
		doc         parsedDocument
		validators  HTTPCache
		notModified bool
	)

	err := state.client.Stream(ctx, rawURL, opts, func(sr *httpx.StreamResponse) error {
		if sr.Status == http.StatusNotModified {
			notModified = true
			return nil
		}

		if sr.Status == http.StatusTooManyRequests && s.limiter != nil && sr.RetryAfter > 0 {
			s.limiter.Cooldown(hostname(rawURL), sr.RetryAfter)
		}

		if sr.Status != http.StatusOK {
			snip, readErr := io.ReadAll(io.LimitReader(sr.Body, maxSnippetBytes))
			if readErr != nil {
				snip = nil
			}
			return fmt.Errorf("source %s: %s returned status %d: %s", state.src.ID, rawURL, sr.Status, snippet(snip))
		}

		validators = HTTPCache{
			ETag:         sr.ETag,
			LastModified: sr.LastModified,
		}

		reader := sr.Body
		var gzCloser io.Closer
		var limitProbe *boundedReader

		if !sr.Uncompressed && isGzipResponse(rawURL, sr.ContentType) {
			gz, gzErr := gzip.NewReader(sr.Body)
			if gzErr != nil {
				return fmt.Errorf("source %s: open gzip %s: %w", state.src.ID, rawURL, gzErr)
			}
			gzCloser = gz
			limitProbe = &boundedReader{r: gz, max: s.maxDecompressedBytes}
			reader = limitProbe
		}

		decoded, decErr := decodeDocument(reader)
		if gzCloser != nil {
			_ = gzCloser.Close() // compressed stream consumed or bounded
		}
		if limitProbe != nil && limitProbe.exceeded {
			return fmt.Errorf("source %s: %s exceeded decompressed size cap of %d bytes",
				state.src.ID, rawURL, s.maxDecompressedBytes)
		}
		if decErr != nil {
			return fmt.Errorf("source %s: decode %s: %w", state.src.ID, rawURL, decErr)
		}

		if sr.Truncated() {
			s.log.WarnContext(ctx, "sitemap body hit the size cap and was truncated",
				"source", state.src.ID, "url", rawURL)
		}

		doc = decoded
		return nil
	})
	if err != nil {
		return parsedDocument{}, HTTPCache{}, false, fmt.Errorf("source %s: fetch %s: %w", state.src.ID, rawURL, err)
	}

	return doc, validators, notModified, nil
}

type boundedReader struct {
	r        io.Reader
	max      int64
	read     int64
	exceeded bool
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	if b.read >= b.max {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, errors.New("decompressed size cap exceeded")
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}

	rem := b.max - b.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}

	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}

func isGzipResponse(rawURL, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "application/gzip") || strings.Contains(ct, "application/x-gzip") {
		return true
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Path), ".gz")
}

func (s *Sitemap) build(src Config, entries []urlEntry) []news.Article {
	out := make([]news.Article, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))

	for _, e := range entries {
		original := strings.TrimSpace(e.Loc)
		if original == "" {
			continue
		}

		canonical, err := news.CanonicalURL(original)
		if err != nil {
			s.log.Debug("skipping unusable sitemap location",
				"source", src.ID, "loc", original, "error", err)
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}

		article := news.Article{
			ID:       news.ID(canonical),
			Title:    strings.TrimSpace(e.News.Title),
			URL:      canonical,
			ImageURL: firstImage(e.Images),
			Keywords: parseKeywords(e.News.Keywords),
		}
		if original != canonical {
			article.OriginalURL = original
		}
		if published, ok := parsePublicationDate(e.News.PublicationDate); ok {
			article.PublishedAt = published
		} else if published, ok := parsePublicationDate(e.LastMod); ok {
			article.PublishedAt = published
		} else {
			s.log.Debug("sitemap entry has no usable publish date",
				"source", src.ID, "url", canonical,
				"publication_date", e.News.PublicationDate, "lastmod", e.LastMod)
		}

		out = append(out, article)
	}

	return out
}

func cloneHTTPCache(in *HTTPCache) HTTPCache {
	if in == nil {
		return HTTPCache{}
	}
	out := HTTPCache{
		ETag:         in.ETag,
		LastModified: in.LastModified,
	}
	if len(in.ChildLastMods) > 0 {
		out.ChildLastMods = maps.Clone(in.ChildLastMods)
	}
	return out
}

func snippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return "<empty>"
	}
	if len(s) > maxSnippetBytes {
		return s[:maxSnippetBytes] + "..."
	}
	return s
}

func hostname(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

var shortSecondLevelLabels = map[string]bool{
	"co": true, "com": true, "org": true, "net": true, "gov": true, "ac": true, "edu": true,
}

func registrableSuffix(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return host
	}

	n := 2
	if len(labels) >= 3 {
		secondLast := labels[len(labels)-2]
		lastLabel := labels[len(labels)-1]
		if shortSecondLevelLabels[secondLast] && len(lastLabel) <= 3 {
			n = 3
		}
	}

	return strings.Join(labels[len(labels)-n:], ".")
}

func sameRegistrableHost(a, b string) bool {
	return registrableSuffix(a) == registrableSuffix(b)
}
