package sink

// Tests in this file are in-package: they substitute the minimal AWS call
// interfaces, which are unexported because nothing outside this package
// has any reason to name them.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
	"github.com/stretchr/testify/require"
)

type fakeSQS struct {
	input       *sqs.SendMessageInput
	err         error
	batchInputs []*sqs.SendMessageBatchInput
	batchFn     func(ctx context.Context, in *sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error)
}

func (f *fakeSQS) SendMessage(_ context.Context, in *sqs.SendMessageInput, _ ...func(*sqs.Options)) (*sqs.SendMessageOutput, error) {
	f.input = in
	if f.err != nil {
		return nil, f.err
	}
	return &sqs.SendMessageOutput{MessageId: aws.String("msg-1")}, nil
}

func (f *fakeSQS) SendMessageBatch(ctx context.Context, in *sqs.SendMessageBatchInput, _ ...func(*sqs.Options)) (*sqs.SendMessageBatchOutput, error) {
	f.batchInputs = append(f.batchInputs, in)
	if f.batchFn != nil {
		return f.batchFn(ctx, in)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &sqs.SendMessageBatchOutput{}, nil
}

func TestSQSSendsTheEventAsJSON(t *testing.T) {
	t.Parallel()

	api := &fakeSQS{}
	s := &SQS{id: "sqs", queueURL: "https://sqs.example/q", api: api}

	enc, err := news.EncodeEvent(news.NewEvent("thehindu", "The Hindu", news.Article{ID: "abc"}))
	require.NoError(t, err)
	require.NoError(t, s.Send(context.Background(), enc))

	require.Equal(t, "sqs", s.Name())
	require.Equal(t, "https://sqs.example/q", aws.ToString(api.input.QueueUrl))
	require.Contains(t, aws.ToString(api.input.MessageBody), `"id":"abc"`)
	require.Equal(t, "thehindu", aws.ToString(api.input.MessageAttributes["source_id"].StringValue))
}

func TestSQSPropagatesTheError(t *testing.T) {
	t.Parallel()

	boom := errors.New("throttled")
	s := &SQS{id: "sqs", queueURL: "q", api: &fakeSQS{err: boom}}

	enc, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "x"}))
	require.NoError(t, err)
	require.ErrorIs(t, s.Send(context.Background(), enc), boom)
}

type fakeSNS struct {
	input       *sns.PublishInput
	err         error
	batchInputs []*sns.PublishBatchInput
	batchFn     func(ctx context.Context, in *sns.PublishBatchInput) (*sns.PublishBatchOutput, error)
}

func (f *fakeSNS) Publish(_ context.Context, in *sns.PublishInput, _ ...func(*sns.Options)) (*sns.PublishOutput, error) {
	f.input = in
	if f.err != nil {
		return nil, f.err
	}
	return &sns.PublishOutput{MessageId: aws.String("msg-1")}, nil
}

func (f *fakeSNS) PublishBatch(ctx context.Context, in *sns.PublishBatchInput, _ ...func(*sns.Options)) (*sns.PublishBatchOutput, error) {
	f.batchInputs = append(f.batchInputs, in)
	if f.batchFn != nil {
		return f.batchFn(ctx, in)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &sns.PublishBatchOutput{}, nil
}

func TestSNSPublishesTheEventAsJSON(t *testing.T) {
	t.Parallel()

	api := &fakeSNS{}
	s := &SNS{id: "sns", topicARN: "arn:aws:sns:::topic", api: api}

	enc, err := news.EncodeEvent(news.NewEvent("thehindu", "The Hindu", news.Article{ID: "abc"}))
	require.NoError(t, err)
	require.NoError(t, s.Send(context.Background(), enc))

	require.Equal(t, "arn:aws:sns:::topic", aws.ToString(api.input.TopicArn))
	require.Contains(t, aws.ToString(api.input.Message), `"id":"abc"`)
	require.Equal(t, "thehindu", aws.ToString(api.input.MessageAttributes["source_id"].StringValue))
}

func TestSNSPropagatesTheError(t *testing.T) {
	t.Parallel()

	boom := errors.New("no such topic")
	s := &SNS{id: "sns", topicARN: "arn", api: &fakeSNS{err: boom}}

	enc, err := news.EncodeEvent(news.NewEvent("s", "S", news.Article{ID: "x"}))
	require.NoError(t, err)
	require.ErrorIs(t, s.Send(context.Background(), enc), boom)
}

func makeEncodedEvents(t *testing.T, count int, payloadBytes int) []news.EncodedEvent {
	t.Helper()
	pad := ""
	if payloadBytes > 0 {
		pad = strings.Repeat("a", payloadBytes)
	}
	evts := make([]news.EncodedEvent, count)
	for i := range count {
		enc, err := news.EncodeEvent(news.NewEvent("src", "Src", news.Article{
			ID:          fmt.Sprintf("id-%d", i),
			Description: pad,
		}))
		require.NoError(t, err)
		evts[i] = enc
	}
	return evts
}

func makeSizedEvent(t *testing.T, id string, bodyBytes int) news.EncodedEvent {
	t.Helper()
	enc, err := news.EncodeEvent(news.NewEvent("src", "Src", news.Article{ID: id}))
	require.NoError(t, err)
	if pad := bodyBytes - len(enc.JSON); pad > 0 {
		enc, err = news.EncodeEvent(news.NewEvent("src", "Src", news.Article{
			ID:          id,
			Description: strings.Repeat("x", pad),
		}))
		require.NoError(t, err)
	}
	return enc
}

func TestSQSSendBatchSplitsMoreThanTenEvents(t *testing.T) {
	t.Parallel()

	api := &fakeSQS{}
	s := &SQS{id: "sqs", queueURL: "https://sqs.example/q", api: api}

	evts := makeEncodedEvents(t, 23, 0)
	errs := s.SendBatch(context.Background(), evts)
	require.Len(t, errs, 23)
	for i, err := range errs {
		require.NoErrorf(t, err, "event %d unexpected error", i)
	}

	require.Len(t, api.batchInputs, 3)
	require.Len(t, api.batchInputs[0].Entries, 10)
	require.Len(t, api.batchInputs[1].Entries, 10)
	require.Len(t, api.batchInputs[2].Entries, 3)
	require.Equal(t, "src", aws.ToString(api.batchInputs[0].Entries[0].MessageAttributes["source_id"].StringValue))
	require.Contains(t, aws.ToString(api.batchInputs[2].Entries[2].MessageBody), `"id":"id-22"`)
}

func TestSQSSendBatchSplitsByPayloadSizeAndIsolatesOversizedEntry(t *testing.T) {
	t.Parallel()

	api := &fakeSQS{}
	s := &SQS{id: "sqs", queueURL: "https://sqs.example/q", api: api}

	const chunk100KiB = 100 * 1024
	const chunk230KiB = 230 * 1024
	evts := []news.EncodedEvent{
		makeSizedEvent(t, "e0", chunk100KiB),
		makeSizedEvent(t, "e1", chunk100KiB),
		makeSizedEvent(t, "e2", chunk100KiB),
		makeSizedEvent(t, "e3", chunk230KiB),
		makeSizedEvent(t, "e4", 1024),
	}

	errs := s.SendBatch(context.Background(), evts)
	require.Len(t, errs, 5)
	for _, err := range errs {
		require.NoError(t, err)
	}

	// [e0, e1] <= 220 KiB, e2 alone (would exceed 220 KiB with e3),
	// oversized e3 alone in 1-item batch, e4 alone.
	require.Len(t, api.batchInputs, 4)
	require.Len(t, api.batchInputs[0].Entries, 2)
	require.Len(t, api.batchInputs[1].Entries, 1)
	require.Len(t, api.batchInputs[2].Entries, 1)
	require.Len(t, api.batchInputs[3].Entries, 1)
	require.Contains(t, aws.ToString(api.batchInputs[2].Entries[0].MessageBody), `"id":"e3"`)
}

func TestSQSSendBatchMapsPartialAndWholeBatchFailures(t *testing.T) {
	t.Parallel()

	boom := errors.New("chunk 2 down")
	api := &fakeSQS{
		batchFn: func(_ context.Context, in *sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error) {
			if len(in.Entries) == 10 {
				return &sqs.SendMessageBatchOutput{
					Failed: []sqstypes.BatchResultErrorEntry{
						{Id: in.Entries[2].Id, Code: aws.String("InvalidMessageContents"), Message: aws.String("bad char")},
						{Id: in.Entries[7].Id, Code: aws.String("InternalError")},
					},
				}, nil
			}
			return nil, boom
		},
	}
	s := &SQS{id: "sqs", queueURL: "https://sqs.example/q", api: api}

	evts := makeEncodedEvents(t, 12, 0)
	errs := s.SendBatch(context.Background(), evts)
	require.Len(t, errs, 12)

	for i := range 10 {
		if i == 2 {
			require.ErrorContains(t, errs[i], "InvalidMessageContents")
			require.ErrorContains(t, errs[i], "bad char")
			continue
		}
		if i == 7 {
			require.ErrorContains(t, errs[i], "InternalError")
			continue
		}
		require.NoErrorf(t, errs[i], "index %d should succeed", i)
	}
	require.ErrorIs(t, errs[10], boom)
	require.ErrorIs(t, errs[11], boom)
}

func TestSQSSendBatchEmptyAndCanceledContext(t *testing.T) {
	t.Parallel()

	api := &fakeSQS{}
	s := &SQS{id: "sqs", queueURL: "https://sqs.example/q", api: api}

	require.Empty(t, s.SendBatch(context.Background(), nil))
	require.Empty(t, api.batchInputs)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	errs := s.SendBatch(ctx, makeEncodedEvents(t, 2, 0))
	require.Len(t, errs, 2)
	require.ErrorIs(t, errs[0], context.Canceled)
	require.ErrorIs(t, errs[1], context.Canceled)
	require.Empty(t, api.batchInputs)
}

func TestSNSSendBatchSplitsByCountAndByteBudget(t *testing.T) {
	t.Parallel()

	api := &fakeSNS{}
	s := &SNS{id: "sns", topicARN: "arn:aws:sns:::topic", api: api}

	evts := makeEncodedEvents(t, 23, 0)
	errs := s.SendBatch(context.Background(), evts)
	require.Len(t, errs, 23)
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Len(t, api.batchInputs, 3)
	require.Len(t, api.batchInputs[0].PublishBatchRequestEntries, 10)
	require.Len(t, api.batchInputs[1].PublishBatchRequestEntries, 10)
	require.Len(t, api.batchInputs[2].PublishBatchRequestEntries, 3)

	// Byte-budget split: 3 x 100 KiB messages must split into [2, 1].
	api.batchInputs = nil
	bigEvts := []news.EncodedEvent{
		makeSizedEvent(t, "s0", 100*1024),
		makeSizedEvent(t, "s1", 100*1024),
		makeSizedEvent(t, "s2", 100*1024),
	}
	bigErrs := s.SendBatch(context.Background(), bigEvts)
	require.Len(t, bigErrs, 3)
	for _, err := range bigErrs {
		require.NoError(t, err)
	}
	require.Len(t, api.batchInputs, 2)
	require.Len(t, api.batchInputs[0].PublishBatchRequestEntries, 2)
	require.Len(t, api.batchInputs[1].PublishBatchRequestEntries, 1)
	for _, batch := range api.batchInputs {
		total := 0
		for _, entry := range batch.PublishBatchRequestEntries {
			total += len(aws.ToString(entry.Message))
		}
		require.LessOrEqual(t, total, awsBatchMaxBytes)
	}
}

func TestSNSSendBatchMapsPartialAndWholeBatchFailures(t *testing.T) {
	t.Parallel()

	boom := errors.New("sns unavailable")
	call := 0
	api := &fakeSNS{
		batchFn: func(_ context.Context, in *sns.PublishBatchInput) (*sns.PublishBatchOutput, error) {
			call++
			if call == 1 {
				return &sns.PublishBatchOutput{
					Failed: []snstypes.BatchResultErrorEntry{
						{Id: in.PublishBatchRequestEntries[4].Id, Code: aws.String("AuthorizationError"), Message: aws.String("denied")},
					},
				}, nil
			}
			return nil, boom
		},
	}
	s := &SNS{id: "sns", topicARN: "arn:aws:sns:::topic", api: api}

	errs := s.SendBatch(context.Background(), makeEncodedEvents(t, 11, 0))
	require.Len(t, errs, 11)
	for i := range 10 {
		if i == 4 {
			require.ErrorContains(t, errs[i], "AuthorizationError")
			continue
		}
		require.NoError(t, errs[i])
	}
	require.ErrorIs(t, errs[10], boom)
}

func TestLoadAWSConfigOptionalIAMAndStaticCreds(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "ENVKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ENVSECRET")

	// Blank static creds fall back to default AWS credential chain.
	iamCfg, err := loadAWSConfig(context.Background(), "q", "ap-south-1", "", "")
	require.NoError(t, err)
	creds, err := iamCfg.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "ENVKEY", creds.AccessKeyID)

	// Explicit static creds override the default chain.
	staticCfg, err := loadAWSConfig(context.Background(), "q", "ap-south-1", "STATICKEY", "STATICSECRET")
	require.NoError(t, err)
	staticCreds, err := staticCfg.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "STATICKEY", staticCreds.AccessKeyID)

	// Half-configured static creds fail loudly without leaking the secret.
	const secret = "LEAKCHECKSECRET"
	_, err = NewSQS(context.Background(), "q", SQSConfig{
		QueueURL:        "https://sqs.example/q",
		Region:          "ap-south-1",
		SecretAccessKey: secret,
	})
	require.ErrorContains(t, err, "access_key_id")
	require.NotContains(t, err.Error(), secret)

	_, err = NewSNS(context.Background(), "t", SNSConfig{
		TopicARN:    "arn:aws:sns:::topic",
		Region:      "ap-south-1",
		AccessKeyID: "AKIAONLY",
	})
	require.ErrorContains(t, err, "secret_access_key")
}

func TestSQSSendBatchHandlesUnknownFailureIDAndUnencodedEvent(t *testing.T) {
	t.Parallel()

	api := &fakeSQS{
		batchFn: func(_ context.Context, _ *sqs.SendMessageBatchInput) (*sqs.SendMessageBatchOutput, error) {
			return &sqs.SendMessageBatchOutput{
				Failed: []sqstypes.BatchResultErrorEntry{
					{Id: aws.String("unexpected-id"), Code: aws.String("UnknownError")},
				},
			}, nil
		},
	}
	s := &SQS{id: "sqs", queueURL: "https://sqs.example/q", api: api}

	// Event without pre-encoded JSON falls back to marshaling on demand.
	errs := s.SendBatch(context.Background(), []news.EncodedEvent{
		{Event: news.NewEvent("src", "Src", news.Article{ID: "raw-1"})},
	})
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[0], "unknown ids")
	require.Contains(t, aws.ToString(api.batchInputs[0].Entries[0].MessageBody), `"id":"raw-1"`)
}
