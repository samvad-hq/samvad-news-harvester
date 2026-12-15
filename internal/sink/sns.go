package sink

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
)

// snsAPI is the subset of SNS calls this sink makes. It is declared here, at
// the consumer, and unexported because nothing else needs to name it.
type snsAPI interface {
	Publish(ctx context.Context, in *sns.PublishInput, opts ...func(*sns.Options)) (*sns.PublishOutput, error)
	PublishBatch(ctx context.Context, in *sns.PublishBatchInput, opts ...func(*sns.Options)) (*sns.PublishBatchOutput, error)
}

var _ BatchSink = (*SNS)(nil)

// SNS delivers events to an Amazon SNS topic.
type SNS struct {
	id       string
	topicARN string
	api      snsAPI
}

// NewSNS returns an SNS sink using static credentials when configured or the
// AWS SDK default credential chain otherwise.
func NewSNS(ctx context.Context, id string, cfg SNSConfig) (*SNS, error) {
	awsCfg, err := loadAWSConfig(ctx, id, cfg.Region, cfg.AccessKeyID, cfg.SecretAccessKey)
	if err != nil {
		return nil, err
	}
	return &SNS{id: id, topicARN: cfg.TopicARN, api: sns.NewFromConfig(awsCfg)}, nil
}

// Name returns the sink ID.
func (s *SNS) Name() string { return s.id }

// Send publishes one event as a JSON message.
func (s *SNS) Send(ctx context.Context, enc news.EncodedEvent) error {
	payload, err := eventPayload(enc)
	if err != nil {
		return err
	}

	_, err = s.api.Publish(ctx, &sns.PublishInput{
		TopicArn:          aws.String(s.topicARN),
		Message:           aws.String(string(payload)),
		MessageAttributes: snsMessageAttributes(enc.Event.SourceID),
	})
	if err != nil {
		return fmt.Errorf("publish to sns: %w", err)
	}
	return nil
}

// SendBatch delivers encoded events via SNS PublishBatch, splitting at most
// 10 entries or 220 KiB per API call and reporting per-index failures.
func (s *SNS) SendBatch(ctx context.Context, evts []news.EncodedEvent) []error {
	return sendAWSBatch(ctx, evts, "publish batch to sns", func(ctx context.Context, chunk []awsBatchEntry) ([]awsBatchFailure, error) {
		entries := make([]types.PublishBatchRequestEntry, len(chunk))
		for i, e := range chunk {
			entries[i] = types.PublishBatchRequestEntry{
				Id:                aws.String(e.id),
				Message:           aws.String(e.body),
				MessageAttributes: snsMessageAttributes(e.sourceID),
			}
		}

		out, err := s.api.PublishBatch(ctx, &sns.PublishBatchInput{
			TopicArn:                   aws.String(s.topicARN),
			PublishBatchRequestEntries: entries,
		})
		if err != nil {
			return nil, err
		}
		if out == nil || len(out.Failed) == 0 {
			return nil, nil
		}

		failures := make([]awsBatchFailure, len(out.Failed))
		for i, f := range out.Failed {
			failures[i] = awsBatchFailure{
				id:      aws.ToString(f.Id),
				code:    aws.ToString(f.Code),
				message: aws.ToString(f.Message),
			}
		}
		return failures, nil
	})
}

func snsMessageAttributes(sourceID string) map[string]types.MessageAttributeValue {
	return map[string]types.MessageAttributeValue{
		awsSourceAttrName: {DataType: aws.String(awsSourceAttrType), StringValue: aws.String(sourceID)},
	}
}
