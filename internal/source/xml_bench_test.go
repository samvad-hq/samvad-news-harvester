package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/httpx"
)

func BenchmarkDecodeDocumentURLSet(b *testing.B) {
	raw, err := os.ReadFile(filepath.Join("testdata", "sitemaps", "hindustantimes.xml"))
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(raw)))

	var r bytes.Reader
	for b.Loop() {
		r.Reset(raw)
		doc, err := decodeDocument(&r)
		if err != nil {
			b.Fatal(err)
		}
		if len(doc.urls) == 0 {
			b.Fatal("expected parsed urls")
		}
	}
}

func BenchmarkDecodeDocumentGzip(b *testing.B) {
	raw, err := os.ReadFile(filepath.Join("testdata", "sitemaps", "hindustantimes.xml"))
	if err != nil {
		b.Fatal(err)
	}

	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(raw); err != nil {
		b.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		b.Fatal(err)
	}

	gzBytes := gzBuf.Bytes()
	b.SetBytes(int64(len(gzBytes)))

	var r bytes.Reader
	for b.Loop() {
		r.Reset(gzBytes)
		gr, err := gzip.NewReader(&r)
		if err != nil {
			b.Fatal(err)
		}
		doc, err := decodeDocument(gr)
		_ = gr.Close() // Benchmark read-only buffer reader; decode errors handled below.
		if err != nil {
			b.Fatal(err)
		}
		if len(doc.urls) == 0 {
			b.Fatal("expected parsed urls")
		}
	}
}

func BenchmarkDecodeDocumentAll23Fixtures(b *testing.B) {
	paths, err := filepath.Glob(filepath.Join("testdata", "sitemaps", "*.xml"))
	if err != nil {
		b.Fatal(err)
	}
	if len(paths) == 0 {
		b.Fatal("no sitemap fixtures found")
	}
	slices.Sort(paths)

	fixtures := make([][]byte, 0, len(paths))
	var totalBytes int64
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			b.Fatal(err)
		}
		fixtures = append(fixtures, raw)
		totalBytes += int64(len(raw))
	}
	b.SetBytes(totalBytes)

	var r bytes.Reader
	for b.Loop() {
		for _, raw := range fixtures {
			r.Reset(raw)
			doc, err := decodeDocument(&r)
			if err != nil {
				b.Fatal(err)
			}
			if len(doc.urls) == 0 && len(doc.children) == 0 {
				b.Fatalf("expected parsed entries across %d fixtures", len(fixtures))
			}
		}
	}
}

func BenchmarkFetchCachedHTTPHindustanTimes(b *testing.B) {
	raw, err := os.ReadFile(filepath.Join("testdata", "sitemaps", "hindustantimes.xml"))
	if err != nil {
		b.Fatal(err)
	}

	const etag = `"ht-bench-v1"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("ETag", etag)
		_, _ = w.Write(raw) // Benchmark fixture write on loopback httptest response.
	}))
	defer srv.Close()

	clients := httpx.NewProxyCache(5*time.Second, httpx.DefaultMaxBodyBytes, httpx.WithPrivateNetworksAllowed())
	fetcher := NewSitemap(clients, slog.New(slog.NewTextHandler(io.Discard, nil)))
	src := Config{
		ID:      "hindustantimes",
		Name:    "Hindustan Times",
		Type:    TypeNewsSitemap,
		URL:     srv.URL + "/sitemap.xml",
		Headers: Headers{UserAgent: "samvad-bench/2.0"},
	}
	ctx := context.Background()

	b.Run("200_uncached", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for b.Loop() {
			res, err := fetcher.FetchCached(ctx, src, nil)
			if err != nil || len(res.Articles) == 0 {
				b.Fatalf("fetch failed: err=%v articles=%d", err, len(res.Articles))
			}
		}
	})

	b.Run("304_not_modified", func(b *testing.B) {
		prev := &HTTPCache{ETag: etag}
		for b.Loop() {
			res, err := fetcher.FetchCached(ctx, src, prev)
			if err != nil || !res.NotModified {
				b.Fatalf("expected 304 not modified: err=%v res=%+v", err, res)
			}
		}
	})
}
