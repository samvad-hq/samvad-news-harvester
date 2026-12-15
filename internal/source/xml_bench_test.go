package source

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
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
