package sink

import (
	"context"
	"encoding/json"
	"fmt"

	"cloud.google.com/go/pubsub/v2"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"google.golang.org/api/option"
)

// PubSub delivers events to a Google Cloud Pub/Sub topic using the client
// library's built-in message bundler.
type PubSub struct {
	id        string
	client    *pubsub.Client
	publisher *pubsub.Publisher
}

// NewPubSub returns a Pub/Sub sink. A blank credentials file uses application
// default credentials.
func NewPubSub(ctx context.Context, id string, cfg PubSubConfig) (*PubSub, error) {
	var opts []option.ClientOption
	if cfg.CredentialsFile != "" {
		opts = append(opts, option.WithAuthCredentialsFile(option.ServiceAccount, cfg.CredentialsFile))
	}

	client, err := pubsub.NewClient(ctx, cfg.ProjectID, opts...)
	if err != nil {
		return nil, fmt.Errorf("sink %s: create pubsub client: %w", id, err)
	}

	return &PubSub{id: id, client: client, publisher: client.Publisher(cfg.Topic)}, nil
}

// Name returns the sink ID.
func (p *PubSub) Name() string { return p.id }

// Send publishes one pre-marshaled event, blocking until confirmed or cancelled.
func (p *PubSub) Send(ctx context.Context, enc news.EncodedEvent) error {
	payload := enc.JSON
	if len(payload) == 0 {
		var err error
		payload, err = json.Marshal(enc.Event)
		if err != nil {
			return fmt.Errorf("marshal event: %w", err)
		}
	}

	result := p.publisher.Publish(ctx, &pubsub.Message{
		Data:       payload,
		Attributes: map[string]string{"source_id": enc.Event.SourceID},
	})
	if _, err := result.Get(ctx); err != nil {
		return fmt.Errorf("publish to pubsub: %w", err)
	}

	return nil
}

// Close flushes the publisher bundler and closes the Pub/Sub client.
func (p *PubSub) Close() error {
	p.publisher.Stop()
	return p.client.Close()
}
