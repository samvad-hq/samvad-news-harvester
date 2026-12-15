package harvest_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/harvest"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/source"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/state"
)

type noopBatchSink struct{}

func (noopBatchSink) Name() string { return "noop" }

func (noopBatchSink) Send(context.Context, news.EncodedEvent) error { return nil }

func (noopBatchSink) SendBatch(_ context.Context, evts []news.EncodedEvent) []error {
	return make([]error, len(evts))
}

func BenchmarkRunOnceStreamed100Articles(b *testing.B) {
	arts := make([]news.Article, 100)
	for i := range arts {
		arts[i] = article(fmt.Sprintf("bench-%d", i))
	}

	h, err := harvest.New(harvest.Deps{
		Sources: testSources("bench"),
		Fetchers: map[string]harvest.Fetcher{
			source.TypeNewsSitemap: &fakeFetcher{articles: map[string][]news.Article{"bench": arts}},
		},
		Enricher: &streamFakeEnricher{
			enrichOneFn: func(_ context.Context, _ source.Config, art news.Article) news.Article {
				art.Description = "enriched"
				return art
			},
		},
		State:               state.None{},
		Sinks:               sink.NewFanout([]sink.Sink{noopBatchSink{}}, discardLogger()),
		Log:                 discardLogger(),
		Interval:            time.Hour,
		SourceConcurrency:   1,
		ArticleConcurrency:  10,
		DeliveryConcurrency: 10,
	})
	if err != nil {
		b.Fatal(err)
	}

	ctx := context.Background()
	for b.Loop() {
		if err := h.RunOnce(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
