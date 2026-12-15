// Package enrich fills in the article metadata a news sitemap does not
// carry. A <url> record has a title and a publication date but no description,
// so each fresh article page is streamed only through its <head> element to
// extract Open Graph, Twitter Card, and standard meta tags.
//
// Enrichment is best effort by design: a page that fails, returns non-HTML,
// or omits metadata keeps the article values provided by the sitemap.
package enrich

import (
	"context"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/httpx"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"golang.org/x/net/html"
	"golang.org/x/sync/errgroup"
)

const maxTitleBytes = 4 << 10

// Scraper streams <head> metadata from article pages.
type Scraper struct {
	clients     *httpx.ProxyCache
	limiter     *httpx.HostLimiter
	concurrency int
	log         *slog.Logger
}

// NewScraper returns a scraper that fetches at most concurrency pages at once,
// paced by limiter.
func NewScraper(clients *httpx.ProxyCache, limiter *httpx.HostLimiter, concurrency int, log *slog.Logger) *Scraper {
	if concurrency < 1 {
		concurrency = 1
	}
	if log == nil {
		log = slog.Default()
	}
	return &Scraper{clients: clients, limiter: limiter, concurrency: concurrency, log: log}
}

// EnrichOne fetches and overlays <head> metadata for a single article.
// Unenrichable articles are returned unchanged.
func (s *Scraper) EnrichOne(ctx context.Context, src source.Config, art news.Article) news.Article {
	if !src.ShouldEnrich() {
		return art
	}

	client, err := s.clients.For(src.Proxy)
	if err != nil {
		s.log.ErrorContext(ctx, "cannot build a client for source, skipping enrichment",
			"source", src.ID, "error", err)
		return art
	}

	return s.fetchOne(ctx, client, src, src.Headers.HTTPHeader(), art)
}

// Enrich overlays <head> metadata across arts concurrently while preserving
// input length and order.
func (s *Scraper) Enrich(ctx context.Context, src source.Config, arts []news.Article) []news.Article {
	out := make([]news.Article, len(arts))
	copy(out, arts)
	if len(arts) == 0 || !src.ShouldEnrich() {
		return out
	}

	client, err := s.clients.For(src.Proxy)
	if err != nil {
		s.log.ErrorContext(ctx, "cannot build a client for source, skipping enrichment",
			"source", src.ID, "error", err)
		return out
	}

	headers := src.Headers.HTTPHeader()

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.concurrency)

	for i := range arts {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			// Each worker writes only to its own pre-populated slot out[i].
			out[i] = s.fetchOne(gctx, client, src, headers, arts[i])
			return nil
		})
	}
	// Goroutines never return errors, so Wait cannot fail.
	_ = g.Wait()

	return out
}

func (s *Scraper) fetchOne(
	ctx context.Context,
	client *httpx.Client,
	src source.Config,
	headers http.Header,
	art news.Article,
) news.Article {
	host := urlHostname(art.URL)
	if s.limiter != nil {
		if err := s.limiter.WaitHost(ctx, host, src.PerHostRPS); err != nil {
			return art
		}
	}

	var meta pageMeta
	var ok bool

	err := client.Stream(ctx, art.URL, httpx.RequestOptions{Headers: headers}, func(sr *httpx.StreamResponse) error {
		if sr.Status == http.StatusTooManyRequests && s.limiter != nil && sr.RetryAfter > 0 {
			s.limiter.Cooldown(host, sr.RetryAfter)
		}

		if sr.Status != http.StatusOK {
			s.log.WarnContext(ctx, "article metadata fetch returned a non-200 status",
				"source", src.ID, "url", art.URL, "status", sr.Status)
			return nil
		}

		if !isHTMLContentType(sr.ContentType) {
			s.log.DebugContext(ctx, "skipping non-html article response",
				"source", src.ID, "url", art.URL, "content_type", sr.ContentType)
			return nil
		}

		meta = parseHeadMeta(sr.Body)
		ok = true
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "article metadata fetch failed",
				"source", src.ID, "url", art.URL, "error", err)
		}
		return art
	}
	if !ok {
		return art
	}

	return apply(art, meta)
}

type pageMeta struct {
	Title       string
	Description string
	ImageURL    string
}

func apply(art news.Article, meta pageMeta) news.Article {
	if meta.Title != "" {
		art.Title = meta.Title
	}
	if meta.Description != "" {
		art.Description = meta.Description
	}
	if meta.ImageURL != "" {
		if resolved := resolveURL(meta.ImageURL, art.URL); resolved != "" {
			art.ImageURL = resolved
		}
	}
	return art
}

type headMeta struct {
	ogTitle      string
	twitterTitle string
	plainTitle   string

	ogDesc      string
	twitterDesc string
	plainDesc   string

	ogImage      string
	twitterImage string
}

func (m *headMeta) accept(prop, name, content string) {
	key := prop
	if key == "" {
		key = name
	}

	switch key {
	case "og:title":
		if m.ogTitle == "" {
			m.ogTitle = content
		}
	case "twitter:title":
		if m.twitterTitle == "" {
			m.twitterTitle = content
		}
	case "og:description":
		if m.ogDesc == "" {
			m.ogDesc = content
		}
	case "twitter:description":
		if m.twitterDesc == "" {
			m.twitterDesc = content
		}
	case "description":
		if m.plainDesc == "" {
			m.plainDesc = content
		}
	case "og:image":
		if m.ogImage == "" {
			m.ogImage = content
		}
	case "twitter:image":
		if m.twitterImage == "" {
			m.twitterImage = content
		}
	}
}

func (m *headMeta) finish() pageMeta {
	return pageMeta{
		Title:       firstNonEmpty(m.ogTitle, m.twitterTitle, m.plainTitle),
		Description: firstNonEmpty(m.ogDesc, m.twitterDesc, m.plainDesc),
		ImageURL:    firstNonEmpty(m.ogImage, m.twitterImage),
	}
}

// parseHeadMeta scans HTML tokens until </head> or <body> and extracts Open
// Graph, Twitter Card, and standard metadata in one streaming pass.
func parseHeadMeta(r interface{ Read([]byte) (int, error) }) pageMeta {
	z := html.NewTokenizer(r)

	var (
		meta     headMeta
		inTitle  bool
		titleBuf strings.Builder
	)

	for {
		switch tt := z.Next(); tt {
		case html.ErrorToken:
			return meta.finish()

		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			switch string(name) {
			case "body":
				return meta.finish()
			case "title":
				if tt == html.StartTagToken && meta.plainTitle == "" {
					inTitle = true
				}
			case "meta":
				if !hasAttr {
					continue
				}
				prop, metaName, content := readMetaAttrs(z)
				if content == "" {
					continue
				}
				meta.accept(prop, metaName, content)
			}

		case html.TextToken:
			if inTitle && titleBuf.Len() < maxTitleBytes {
				titleBuf.Write(z.Text())
			}

		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "title":
				if inTitle {
					inTitle = false
					if meta.plainTitle == "" {
						meta.plainTitle = strings.TrimSpace(titleBuf.String())
					}
				}
			case "head":
				return meta.finish()
			}
		}
	}
}

func readMetaAttrs(z *html.Tokenizer) (prop, name, content string) {
	for {
		k, v, more := z.TagAttr()
		switch string(k) {
		case "property":
			prop = strings.ToLower(strings.TrimSpace(string(v)))
		case "name":
			name = strings.ToLower(strings.TrimSpace(string(v)))
		case "content":
			content = strings.TrimSpace(string(v))
		}
		if !more {
			return prop, name, content
		}
	}
}

func isHTMLContentType(ct string) bool {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func urlHostname(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func resolveURL(raw, base string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if parsed.IsAbs() {
		return parsed.String()
	}

	baseURL, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return baseURL.ResolveReference(parsed).String()
}
