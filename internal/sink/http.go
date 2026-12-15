package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
)

const maxErrorBodyBytes = 512

// HTTP delivers events to a webhook, either individually or as a JSON array when
// Batch is enabled.
type HTTP struct {
	id       string
	method   string
	url      string
	redacted string
	batch    bool
	headers  map[string]string
	client   *http.Client
}

// NewHTTP returns a webhook sink with pooled HTTP connections.
func NewHTTP(id string, cfg HTTPConfig) (*HTTP, error) {
	method := cfg.Method
	if method == "" {
		method = defaultHTTPMethod
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}

	transport := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}

	return &HTTP{
		id:       id,
		method:   method,
		url:      cfg.URL,
		redacted: redactURL(cfg.URL),
		batch:    cfg.Batch,
		headers:  cfg.Headers,
		client:   &http.Client{Timeout: timeout, Transport: transport},
	}, nil
}

// Name returns the sink ID.
func (h *HTTP) Name() string { return h.id }

// Send posts a single pre-marshaled event as JSON.
func (h *HTTP) Send(ctx context.Context, enc news.EncodedEvent) error {
	payload, err := payloadBytes(enc)
	if err != nil {
		return err
	}
	return h.postPayload(ctx, payload)
}

// SendBatch delivers evts as one JSON array when batch mode is enabled, or
// dispatches single requests otherwise.
func (h *HTTP) SendBatch(ctx context.Context, evts []news.EncodedEvent) []error {
	if len(evts) == 0 {
		return nil
	}

	errs := make([]error, len(evts))
	if !h.batch {
		if len(evts) == 1 {
			errs[0] = h.Send(ctx, evts[0])
			return errs
		}

		var wg sync.WaitGroup
		for i, evt := range evts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = h.Send(ctx, evt)
			}()
		}
		wg.Wait()
		return errs
	}

	payload, err := encodeJSONArray(evts)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}

	batchErr := h.postPayload(ctx, payload)
	if batchErr != nil {
		for i := range errs {
			errs[i] = batchErr
		}
	}

	return errs
}

func (h *HTTP) postPayload(ctx context.Context, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, h.method, h.url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("post to %s: %w", h.redacted, stripRequestURL(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body) // drain small error/ack body so connection returns to pool
		_ = resp.Body.Close()                 // response fully consumed or drained
	}()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if readErr != nil {
			body = nil
		}
		return fmt.Errorf("webhook returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return nil
}

func payloadBytes(enc news.EncodedEvent) ([]byte, error) {
	if len(enc.JSON) > 0 {
		return enc.JSON, nil
	}

	raw, err := json.Marshal(enc.Event)
	if err != nil {
		return nil, fmt.Errorf("marshal event %s: %w", enc.Event.Article.ID, err)
	}
	return raw, nil
}

func encodeJSONArray(evts []news.EncodedEvent) ([]byte, error) {
	total := 2 + len(evts)
	for _, enc := range evts {
		total += len(enc.JSON)
	}

	var buf bytes.Buffer
	buf.Grow(total)
	buf.WriteByte('[')

	for i, enc := range evts {
		if i > 0 {
			buf.WriteByte(',')
		}
		raw, err := payloadBytes(enc)
		if err != nil {
			return nil, err
		}
		buf.Write(raw)
	}

	buf.WriteByte(']')
	return buf.Bytes(), nil
}

func stripRequestURL(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Err
	}
	return err
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable url>"
	}
	if u.Path == "" || u.Path == "/" {
		return fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, u.Path)
	}
	return fmt.Sprintf("%s://%s/…", u.Scheme, u.Host)
}
