package enrich

import (
	"bytes"
	"strings"
	"testing"
)

func BenchmarkParseHeadMeta500KBBody(b *testing.B) {
	head := `<!doctype html><html><head>
<meta charset="utf-8">
<title>Breaking News Headline — Example Publisher</title>
<meta name="description" content="Fallback description from standard meta tag.">
<meta property="og:title" content="Open Graph Headline">
<meta property="og:description" content="Rich Open Graph summary for readers.">
<meta property="og:image" content="/assets/hero.jpg">
<meta name="twitter:image" content="https://cdn.example.com/tw.jpg">
</head><body>`
	bodyChunk := strings.Repeat(`<p>Story body paragraph with <a href="/link">inline markup</a> and words.</p>`, 6000)
	doc := []byte(head + bodyChunk + `</body></html>`)

	b.SetBytes(int64(len(doc)))

	var r bytes.Reader
	for b.Loop() {
		r.Reset(doc)
		meta := parseHeadMeta(&r)
		if meta.Title != "Open Graph Headline" || meta.ImageURL != "/assets/hero.jpg" {
			b.Fatalf("unexpected meta: %+v", meta)
		}
	}
}
