package news

import (
	"testing"
	"time"
)

func BenchmarkCanonicalURL(b *testing.B) {
	const raw = "HTTPS://Example.COM:443/news/2026/12/15/story?utm_source=x&id=42#top"
	for b.Loop() {
		if _, err := CanonicalURL(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeEvent(b *testing.B) {
	evt := NewEvent("thehindu", "The Hindu", Article{
		ID:          ID("https://www.thehindu.com/news/story-1"),
		Title:       "Parliament Passes Digital Bill After Marathon Debate",
		URL:         "https://www.thehindu.com/news/story-1",
		Description: "Lawmakers approved the revised framework following committee amendments.",
		ImageURL:    "https://www.thehindu.com/img/story-1.jpg",
		Keywords:    []string{"policy", "technology", "parliament"},
		PublishedAt: time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC),
	})

	for b.Loop() {
		enc, err := EncodeEvent(evt)
		if err != nil {
			b.Fatal(err)
		}
		if len(enc.JSON) == 0 {
			b.Fatal("empty encoded json")
		}
	}
}
