package news

import (
	"encoding/json"
	"fmt"
	"time"
)

// SchemaVersion is the event payload schema version emitted by V2.
const SchemaVersion = 2

// Article is one story discovered at a source. URL is always canonical;
// OriginalURL records the form the sitemap used when the two differ, so a
// consumer can trace an event back to the publisher's own link.
type Article struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	OriginalURL string    `json:"original_url,omitempty"`
	Description string    `json:"description,omitempty"`
	ImageURL    string    `json:"image_url,omitempty"`
	Keywords    []string  `json:"keywords,omitempty"`
	PublishedAt time.Time `json:"published_at,omitzero"`
}

// Event is the payload delivered to every sink.
//
// Delivery is at-least-once: a sink may receive a duplicate across retries or
// crashes before state commit, so consumers must key on Article.ID.
type Event struct {
	SchemaVersion int       `json:"schema_version"`
	SourceID      string    `json:"source_id"`
	SourceName    string    `json:"source_name"`
	Article       Article   `json:"article"`
	CollectedAt   time.Time `json:"collected_at"`
}

// EncodedEvent pairs an Event with its pre-marshaled JSON payload so fan-out
// across multiple sinks serializes each event once.
type EncodedEvent struct {
	Event Event
	JSON  []byte
}

// NewEvent wraps an article for delivery, stamping schema version and UTC
// collection time.
func NewEvent(sourceID, sourceName string, article Article) Event {
	return Event{
		SchemaVersion: SchemaVersion,
		SourceID:      sourceID,
		SourceName:    sourceName,
		Article:       article,
		CollectedAt:   time.Now().UTC(),
	}
}

// EncodeEvent marshals evt to JSON once for sink delivery and outbox storage.
func EncodeEvent(evt Event) (EncodedEvent, error) {
	payload, err := json.Marshal(evt)
	if err != nil {
		return EncodedEvent{}, fmt.Errorf("marshal event %s: %w", evt.Article.ID, err)
	}

	return EncodedEvent{
		Event: evt,
		JSON:  payload,
	}, nil
}
