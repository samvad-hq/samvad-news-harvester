package sink_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/sink"
	"github.com/stretchr/testify/require"
)

func writeSinks(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sinks.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoadFileReadsEverySinkType(t *testing.T) {
	t.Setenv("TEST_WEBHOOK_URL", "https://hooks.example/news")

	path := writeSinks(t, `
sinks:
  - id: local-log
    type: log
    log:
      level: info
  - id: webhook
    type: http
    enabled: false
    http:
      url: ${TEST_WEBHOOK_URL}
      timeout: 10s
      batch: true
      headers:
        Authorization: Bearer secret
`)

	got, err := sink.LoadFile(path)
	require.NoError(t, err)
	require.Len(t, got, 2)

	require.Equal(t, sink.TypeLog, got[0].Type)
	require.True(t, got[0].IsEnabled(), "a sink with no enabled field defaults to on")

	require.Equal(t, sink.TypeHTTP, got[1].Type)
	require.False(t, got[1].IsEnabled())
	require.Equal(t, "https://hooks.example/news", got[1].HTTP.URL)
	require.Equal(t, 10*time.Second, got[1].HTTP.Timeout)
	require.True(t, got[1].HTTP.Batch)
	require.Equal(t, "POST", got[1].HTTP.Method, "method defaults to POST")
}

func TestLoadFileRejects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		body     string
		contains string
	}{
		{
			name:     "missing id",
			body:     "sinks:\n  - type: log\n    log: {}\n",
			contains: "id is required",
		},
		{
			name:     "unknown type",
			body:     "sinks:\n  - id: x\n    type: kafka\n",
			contains: "unsupported type",
		},
		{
			name:     "http without a block",
			body:     "sinks:\n  - id: x\n    type: http\n",
			contains: "http block is required",
		},
		{
			name:     "http without a url",
			body:     "sinks:\n  - id: x\n    type: http\n    http:\n      method: POST\n",
			contains: "http.url is required",
		},
		{
			name:     "http with an unexpanded env var",
			body:     "sinks:\n  - id: x\n    type: http\n    http:\n      url: \"\"\n",
			contains: "http.url is required",
		},
		{
			name:     "sqs missing region",
			body:     "sinks:\n  - id: x\n    type: aws-sqs\n    sqs:\n      queue_url: https://sqs.example/q\n",
			contains: "sqs.region is required",
		},
		{
			name:     "sqs access_key_id without secret_access_key",
			body:     "sinks:\n  - id: x\n    type: aws-sqs\n    sqs:\n      queue_url: https://sqs.example/q\n      region: ap-south-1\n      access_key_id: AKIAEXAMPLE\n",
			contains: "sqs.secret_access_key is required",
		},
		{
			name:     "sqs secret_access_key without access_key_id",
			body:     "sinks:\n  - id: x\n    type: aws-sqs\n    sqs:\n      queue_url: https://sqs.example/q\n      region: ap-south-1\n      secret_access_key: SECRET\n",
			contains: "sqs.access_key_id is required",
		},
		{
			name:     "sqs access_key_id with blank secret_access_key",
			body:     "sinks:\n  - id: x\n    type: aws-sqs\n    sqs:\n      queue_url: https://sqs.example/q\n      region: ap-south-1\n      access_key_id: AKIAEXAMPLE\n      secret_access_key: \"   \"\n",
			contains: "sqs.secret_access_key is required",
		},
		{
			name:     "sns access_key_id without secret_access_key",
			body:     "sinks:\n  - id: x\n    type: aws-sns\n    sns:\n      topic_arn: arn:aws:sns:ap-south-1:123456789012:news\n      region: ap-south-1\n      access_key_id: AKIAEXAMPLE\n",
			contains: "sns.secret_access_key is required",
		},
		{
			name:     "sns secret_access_key without access_key_id",
			body:     "sinks:\n  - id: x\n    type: aws-sns\n    sns:\n      topic_arn: arn:aws:sns:ap-south-1:123456789012:news\n      region: ap-south-1\n      secret_access_key: SECRET\n",
			contains: "sns.access_key_id is required",
		},
		{
			name:     "duplicate ids",
			body:     "sinks:\n  - id: x\n    type: log\n    log: {}\n  - id: x\n    type: log\n    log: {}\n",
			contains: "duplicate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := sink.LoadFile(writeSinks(t, tt.body))
			require.ErrorContains(t, err, tt.contains)
		})
	}
}

// TestLoadFileRejectsAMalformedWebhookURLWithoutLeakingItsSecret pins the
// fix for the credential leak the re-review found: a mistyped scheme
// (here "htp") fails url.Parse's scheme check, and the old error message
// reproduced cfg.URL verbatim via %q. For a Slack-style webhook the
// token lives in the path itself, so that error handed the secret to
// anyone who ran -validate and saw it on stderr, or to anything that
// captured the log.
func TestLoadFileRejectsAMalformedWebhookURLWithoutLeakingItsSecret(t *testing.T) {
	t.Parallel()

	const secret = "SUPERSECRETTOKEN"
	_, err := sink.LoadFile(writeSinks(t, "sinks:\n  - id: x\n    type: http\n    http:\n"+
		"      url: htp://hooks.slack.com/services/T00000000/B00000000/"+secret+"\n"))
	require.Error(t, err)
	require.ErrorContains(t, err, "must be an absolute http or https url")
	require.NotContains(t, err.Error(), secret)
}

func TestDisabledSinksAreStillValidated(t *testing.T) {
	t.Parallel()

	// A disabled sink with a broken config should fail loudly now rather
	// than the first time someone enables it in production.
	_, err := sink.LoadFile(writeSinks(t, "sinks:\n  - id: x\n    type: http\n    enabled: false\n"))
	require.Error(t, err)
}

func TestLoadFileAllowsSQSAndSNSWithoutStaticCredentials(t *testing.T) {
	t.Parallel()

	path := writeSinks(t, `
sinks:
  - id: sqs-iam
    type: aws-sqs
    sqs:
      queue_url: https://sqs.ap-south-1.amazonaws.com/123456789012/news
      region: ap-south-1
  - id: sns-iam
    type: aws-sns
    sns:
      topic_arn: arn:aws:sns:ap-south-1:123456789012:news
      region: ap-south-1
  - id: sqs-static
    type: aws-sqs
    sqs:
      queue_url: "  https://sqs.ap-south-1.amazonaws.com/123456789012/other  "
      region: " ap-south-1 "
      access_key_id: " AKIAEXAMPLE "
      secret_access_key: " secret-value "
`)

	got, err := sink.LoadFile(path)
	require.NoError(t, err)
	require.Len(t, got, 3)

	require.Empty(t, got[0].SQS.AccessKeyID)
	require.Empty(t, got[0].SQS.SecretAccessKey)
	require.Empty(t, got[1].SNS.AccessKeyID)
	require.Empty(t, got[1].SNS.SecretAccessKey)

	require.Equal(t, "https://sqs.ap-south-1.amazonaws.com/123456789012/other", got[2].SQS.QueueURL)
	require.Equal(t, "ap-south-1", got[2].SQS.Region)
	require.Equal(t, "AKIAEXAMPLE", got[2].SQS.AccessKeyID)
	require.Equal(t, "secret-value", got[2].SQS.SecretAccessKey)
}

func TestLoadFileHalfAWSCredentialErrorsDoNotLeakSecret(t *testing.T) {
	t.Parallel()

	const secret = "TOPSECRETKEYVALUE"
	for _, body := range []string{
		"sinks:\n  - id: q\n    type: aws-sqs\n    sqs:\n      queue_url: https://sqs.example/q\n      region: ap-south-1\n      secret_access_key: " + secret + "\n",
		"sinks:\n  - id: t\n    type: aws-sns\n    sns:\n      topic_arn: arn:aws:sns:ap-south-1:1:news\n      region: ap-south-1\n      secret_access_key: " + secret + "\n",
	} {
		_, err := sink.LoadFile(writeSinks(t, body))
		require.Error(t, err)
		require.NotContains(t, err.Error(), secret)
	}
}
