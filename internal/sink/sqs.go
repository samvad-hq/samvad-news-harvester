package sink

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
)

const (
	// awsBatchMaxItems is the per-call entry limit shared by SQS
	// SendMessageBatch and SNS PublishBatch.
	awsBatchMaxItems = 10

	// awsBatchMaxBytes caps batch payload + attribute bytes under SNS's 256 KiB
	// limit so SQS and SNS share one safe chunking budget with headroom.
	awsBatchMaxBytes = 220 * 1024

	awsSourceAttrName = "source_id"
	awsSourceAttrType = "String"
)

// sqsAPI is the subset of SQS calls this sink makes. It is declared here, at
// the consumer, and unexported because nothing else needs to name it.
type sqsAPI interface {
	SendMessage(ctx context.Context, in *sqs.SendMessageInput, opts ...func(*sqs.Options)) (*sqs.SendMessageOutput, error)
	SendMessageBatch(ctx context.Context, in *sqs.SendMessageBatchInput, opts ...func(*sqs.Options)) (*sqs.SendMessageBatchOutput, error)
}

var _ BatchSink = (*SQS)(nil)

// SQS delivers events to an Amazon SQS queue.
type SQS struct {
	id       string
	queueURL string
	api      sqsAPI
}

// NewSQS returns an SQS sink using static credentials when configured or the
// AWS SDK default credential chain otherwise.
func NewSQS(ctx context.Context, id string, cfg SQSConfig) (*SQS, error) {
	awsCfg, err := loadAWSConfig(ctx, id, cfg.Region, cfg.AccessKeyID, cfg.SecretAccessKey)
	if err != nil {
		return nil, err
	}
	return &SQS{id: id, queueURL: cfg.QueueURL, api: sqs.NewFromConfig(awsCfg)}, nil
}

// Name returns the sink ID.
func (s *SQS) Name() string { return s.id }

// Send delivers one event as a JSON message body, with the source ID as a
// message attribute so consumers can filter without parsing the payload.
func (s *SQS) Send(ctx context.Context, enc news.EncodedEvent) error {
	payload, err := eventPayload(enc)
	if err != nil {
		return err
	}

	_, err = s.api.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:          aws.String(s.queueURL),
		MessageBody:       aws.String(string(payload)),
		MessageAttributes: sqsMessageAttributes(enc.Event.SourceID),
	})
	if err != nil {
		return fmt.Errorf("send to sqs: %w", err)
	}
	return nil
}

// SendBatch delivers encoded events via SQS SendMessageBatch, splitting at
// most 10 entries or 220 KiB per API call and reporting per-index failures.
func (s *SQS) SendBatch(ctx context.Context, evts []news.EncodedEvent) []error {
	return sendAWSBatch(ctx, evts, "send batch to sqs", func(ctx context.Context, chunk []awsBatchEntry) ([]awsBatchFailure, error) {
		entries := make([]types.SendMessageBatchRequestEntry, len(chunk))
		for i, e := range chunk {
			entries[i] = types.SendMessageBatchRequestEntry{
				Id:                aws.String(e.id),
				MessageBody:       aws.String(e.body),
				MessageAttributes: sqsMessageAttributes(e.sourceID),
			}
		}

		out, err := s.api.SendMessageBatch(ctx, &sqs.SendMessageBatchInput{
			QueueUrl: aws.String(s.queueURL),
			Entries:  entries,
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

func sqsMessageAttributes(sourceID string) map[string]types.MessageAttributeValue {
	return map[string]types.MessageAttributeValue{
		awsSourceAttrName: {DataType: aws.String(awsSourceAttrType), StringValue: aws.String(sourceID)},
	}
}

func loadAWSConfig(ctx context.Context, id, region, accessKeyID, secretAccessKey string) (aws.Config, error) {
	region = strings.TrimSpace(region)
	accessKeyID = strings.TrimSpace(accessKeyID)
	secretAccessKey = strings.TrimSpace(secretAccessKey)

	opts := []func(*awscfg.LoadOptions) error{
		awscfg.WithRegion(region),
	}
	if accessKeyID != "" || secretAccessKey != "" {
		if accessKeyID == "" || secretAccessKey == "" {
			return aws.Config{}, fmt.Errorf("sink %s: aws static credentials require both access_key_id and secret_access_key", id)
		}
		creds := credentials.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, "")
		opts = append(opts, awscfg.WithCredentialsProvider(creds))
	}

	cfg, err := awscfg.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("sink %s: load aws config: %w", id, err)
	}
	return cfg, nil
}

type awsBatchEntry struct {
	id       string
	body     string
	sourceID string
	byteSize int
	origIdx  int
}

type awsBatchFailure struct {
	id      string
	code    string
	message string
}

func eventPayload(enc news.EncodedEvent) ([]byte, error) {
	if len(enc.JSON) > 0 {
		return enc.JSON, nil
	}
	payload, err := json.Marshal(enc.Event)
	if err != nil {
		return nil, fmt.Errorf("marshal event: %w", err)
	}
	return payload, nil
}

func sendAWSBatch(
	ctx context.Context,
	evts []news.EncodedEvent,
	op string,
	send func(context.Context, []awsBatchEntry) ([]awsBatchFailure, error),
) []error {
	if len(evts) == 0 {
		return nil
	}

	errs := make([]error, len(evts))
	entries := make([]awsBatchEntry, 0, len(evts))
	for i, enc := range evts {
		payload, err := eventPayload(enc)
		if err != nil {
			errs[i] = err
			continue
		}
		entries = append(entries, awsBatchEntry{
			id:       strconv.Itoa(i),
			body:     string(payload),
			sourceID: enc.Event.SourceID,
			byteSize: len(payload) + len(awsSourceAttrName) + len(awsSourceAttrType) + len(enc.Event.SourceID),
			origIdx:  i,
		})
	}

	for start := 0; start < len(entries); {
		if ctxErr := ctx.Err(); ctxErr != nil {
			for k := start; k < len(entries); k++ {
				errs[entries[k].origIdx] = fmt.Errorf("%s: %w", op, ctxErr)
			}
			break
		}

		end := nextBatchEnd(entries, start)
		chunk := entries[start:end]
		failures, err := send(ctx, chunk)
		if err != nil {
			wrapped := fmt.Errorf("%s: %w", op, err)
			for _, e := range chunk {
				errs[e.origIdx] = wrapped
			}
		} else if len(failures) > 0 {
			recordBatchFailures(op, chunk, failures, errs)
		}
		start = end
	}
	return errs
}

func nextBatchEnd(entries []awsBatchEntry, start int) int {
	end := start
	totalBytes := 0
	for end < len(entries) && end-start < awsBatchMaxItems {
		size := entries[end].byteSize
		// Always accept at least one entry per batch so an oversized payload does not stall.
		if end > start && totalBytes+size > awsBatchMaxBytes {
			break
		}
		totalBytes += size
		end++
	}
	return end
}

func recordBatchFailures(op string, chunk []awsBatchEntry, failures []awsBatchFailure, errs []error) {
	idxByID := make(map[string]int, len(chunk))
	for _, e := range chunk {
		idxByID[e.id] = e.origIdx
	}

	unmapped := 0
	for _, f := range failures {
		origIdx, ok := idxByID[f.id]
		if !ok {
			unmapped++
			continue
		}
		errs[origIdx] = formatBatchFailure(op, f)
	}
	if unmapped > 0 {
		fallback := fmt.Errorf("%s: %d batch entries failed with unknown ids", op, unmapped)
		for _, e := range chunk {
			if errs[e.origIdx] == nil {
				errs[e.origIdx] = fallback
			}
		}
	}
}

func formatBatchFailure(op string, f awsBatchFailure) error {
	if f.message == "" {
		return fmt.Errorf("%s: entry %s failed (%s)", op, f.id, f.code)
	}
	return fmt.Errorf("%s: entry %s failed (%s): %s", op, f.id, f.code, f.message)
}
