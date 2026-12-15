package news_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/stretchr/testify/require"
)

func TestNewEventStampsSchemaVersionAndUTC(t *testing.T) {
	t.Parallel()

	before := time.Now().UTC()
	evt := news.NewEvent("thehindu", "The Hindu", news.Article{ID: "abc"})
	after := time.Now().UTC()

	require.Equal(t, news.SchemaVersion, evt.SchemaVersion)
	require.Equal(t, 2, evt.SchemaVersion)
	require.Equal(t, "thehindu", evt.SourceID)
	require.Equal(t, "The Hindu", evt.SourceName)
	require.Equal(t, "abc", evt.Article.ID)
	require.Equal(t, time.UTC, evt.CollectedAt.Location())
	require.False(t, evt.CollectedAt.Before(before))
	require.False(t, evt.CollectedAt.After(after))
}

func TestEventJSONShape(t *testing.T) {
	t.Parallel()

	evt := news.NewEvent("thehindu", "The Hindu", news.Article{
		ID:    "abc",
		Title: "Headline",
		URL:   "https://www.thehindu.com/story",
	})
	evt.CollectedAt = time.Date(2026, 9, 6, 5, 0, 0, 0, time.UTC)

	encoded, err := news.EncodeEvent(evt)
	require.NoError(t, err)
	require.Equal(t, evt, encoded.Event)

	var got map[string]any
	require.NoError(t, json.Unmarshal(encoded.JSON, &got))

	require.Equal(t, float64(2), got["schema_version"])
	require.Equal(t, "thehindu", got["source_id"])
	require.Equal(t, "The Hindu", got["source_name"])
	require.Equal(t, "2026-09-06T05:00:00Z", got["collected_at"])

	article, ok := got["article"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "abc", article["id"])
	require.Equal(t, "https://www.thehindu.com/story", article["url"])

	// Duplicate source_id and zero optional fields are omitted in v2.
	require.NotContains(t, article, "source_id")
	require.NotContains(t, article, "published_at")
	require.NotContains(t, article, "description")
	require.NotContains(t, article, "image_url")
	require.NotContains(t, article, "keywords")
	require.NotContains(t, article, "original_url")
}

func TestEventJSONIncludesNonZeroPublishedAt(t *testing.T) {
	t.Parallel()

	evt := news.NewEvent("thehindu", "The Hindu", news.Article{
		ID:          "abc",
		Title:       "Headline",
		URL:         "https://www.thehindu.com/story",
		PublishedAt: time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC),
	})

	encoded, err := news.EncodeEvent(evt)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(encoded.JSON, &got))

	article := got["article"].(map[string]any)
	require.Equal(t, "2026-09-06T04:00:00Z", article["published_at"])
}
