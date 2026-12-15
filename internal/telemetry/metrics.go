// Package telemetry exposes process health, readiness, and Prometheus-format
// operational metrics over an HTTP server.
package telemetry

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var durationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// Metrics stores lock-free counters, gauges, and crawl-duration histograms.
// A nil *Metrics receiver is safe for every recording method.
type Metrics struct {
	sourceErrors  counterVec[sourceStageKey]
	httpCache     counterVec[sourceOutcomeKey]
	articles      counterVec[sourceStageKey]
	sinkDelivery  counterVec[sinkStatusKey]
	outboxPending counterVec[sinkKey]
	outboxRetries counterVec[sinkKey]
	outboxDropped counterVec[sinkReasonKey]
	crawlDuration histVec
}

type sourceStageKey struct {
	source string
	stage  string
}

type sourceOutcomeKey struct {
	source  string
	outcome string
}

type sinkStatusKey struct {
	sink   string
	status string
}

type sinkKey struct {
	sink string
}

type sinkReasonKey struct {
	sink   string
	reason string
}

// NewMetrics creates an empty metrics registry.
func NewMetrics() *Metrics {
	return &Metrics{
		sourceErrors:  newCounterVec[sourceStageKey](),
		httpCache:     newCounterVec[sourceOutcomeKey](),
		articles:      newCounterVec[sourceStageKey](),
		sinkDelivery:  newCounterVec[sinkStatusKey](),
		outboxPending: newCounterVec[sinkKey](),
		outboxRetries: newCounterVec[sinkKey](),
		outboxDropped: newCounterVec[sinkReasonKey](),
		crawlDuration: newHistVec(),
	}
}

// RecordCrawl records the elapsed crawl duration for sourceID and increments
// the source error counter when errStage is non-empty.
func (m *Metrics) RecordCrawl(sourceID, errStage string, duration time.Duration) {
	if m == nil {
		return
	}

	m.crawlDuration.observe(sourceID, duration.Seconds())

	if errStage != "" {
		m.sourceErrors.add(sourceStageKey{source: sourceID, stage: errStage}, 1)
	}
}

// IncHTTPCache increments the conditional HTTP cache outcome counter for sourceID.
func (m *Metrics) IncHTTPCache(sourceID, outcome string) {
	if m == nil {
		return
	}

	m.httpCache.add(sourceOutcomeKey{source: sourceID, outcome: outcome}, 1)
}

// AddArticles adds n to the article stage counter for sourceID.
func (m *Metrics) AddArticles(sourceID, stage string, n int) {
	if m == nil || n <= 0 {
		return
	}

	m.articles.add(sourceStageKey{source: sourceID, stage: stage}, int64(n))
}

// IncSinkDelivery adds n to the sink delivery outcome counter for sinkID.
func (m *Metrics) IncSinkDelivery(sinkID, status string, n int) {
	if m == nil || n <= 0 {
		return
	}

	m.sinkDelivery.add(sinkStatusKey{sink: sinkID, status: status}, int64(n))
}

// SetOutboxPending sets the current pending outbox item count for sinkID.
func (m *Metrics) SetOutboxPending(sinkID string, n int64) {
	if m == nil {
		return
	}

	m.outboxPending.set(sinkKey{sink: sinkID}, n)
}

// IncOutboxRetry increments the outbox retry attempt counter for sinkID.
func (m *Metrics) IncOutboxRetry(sinkID string) {
	if m == nil {
		return
	}

	m.outboxRetries.add(sinkKey{sink: sinkID}, 1)
}

// IncOutboxDropped increments the dead-lettered outbox drop counter for sinkID.
func (m *Metrics) IncOutboxDropped(sinkID, reason string) {
	if m == nil {
		return
	}

	m.outboxDropped.add(sinkReasonKey{sink: sinkID, reason: reason}, 1)
}

// WritePrometheus writes all collected metrics in Prometheus text format.
func (m *Metrics) WritePrometheus(w io.Writer) error {
	if m == nil {
		return nil
	}

	pw := &promWriter{w: w}

	writeCounterSection(pw, "harvester_source_errors_total", "Total source crawl errors by stage.", &m.sourceErrors, func(k sourceStageKey) string {
		return fmt.Sprintf(`{source="%s",stage="%s"}`, escapeLabel(k.source), escapeLabel(k.stage))
	})
	writeCounterSection(pw, "harvester_http_cache_total", "Conditional HTTP cache outcomes per source.", &m.httpCache, func(k sourceOutcomeKey) string {
		return fmt.Sprintf(`{outcome="%s",source="%s"}`, escapeLabel(k.outcome), escapeLabel(k.source))
	})
	writeCounterSection(pw, "harvester_articles_total", "Articles processed per source and stage.", &m.articles, func(k sourceStageKey) string {
		return fmt.Sprintf(`{source="%s",stage="%s"}`, escapeLabel(k.source), escapeLabel(k.stage))
	})
	writeCounterSection(pw, "harvester_sink_deliveries_total", "Event delivery outcomes per sink.", &m.sinkDelivery, func(k sinkStatusKey) string {
		return fmt.Sprintf(`{sink="%s",status="%s"}`, escapeLabel(k.sink), escapeLabel(k.status))
	})
	writeGaugeSection(pw, "harvester_outbox_pending", "Pending outbox items per sink.", &m.outboxPending, func(k sinkKey) string {
		return fmt.Sprintf(`{sink="%s"}`, escapeLabel(k.sink))
	})
	writeCounterSection(pw, "harvester_outbox_retries_total", "Outbox delivery retry attempts per sink.", &m.outboxRetries, func(k sinkKey) string {
		return fmt.Sprintf(`{sink="%s"}`, escapeLabel(k.sink))
	})
	writeCounterSection(pw, "harvester_outbox_dropped_total", "Outbox items dropped before delivery.", &m.outboxDropped, func(k sinkReasonKey) string {
		return fmt.Sprintf(`{reason="%s",sink="%s"}`, escapeLabel(k.reason), escapeLabel(k.sink))
	})

	m.crawlDuration.writePrometheus(pw, "harvester_crawl_duration_seconds", "Source crawl duration in seconds.")

	return pw.err
}

type promWriter struct {
	w   io.Writer
	err error
}

func (p *promWriter) printf(format string, args ...any) {
	if p.err != nil {
		return
	}
	_, p.err = fmt.Fprintf(p.w, format, args...)
}

type counterVec[K comparable] struct {
	mu     sync.RWMutex
	series map[K]*atomic.Int64
}

func newCounterVec[K comparable]() counterVec[K] {
	return counterVec[K]{series: make(map[K]*atomic.Int64)}
}

func (c *counterVec[K]) cell(key K) *atomic.Int64 {
	c.mu.RLock()
	val, ok := c.series[key]
	c.mu.RUnlock()
	if ok {
		return val
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if val, ok := c.series[key]; ok {
		return val
	}

	val = &atomic.Int64{}
	c.series[key] = val

	return val
}

func (c *counterVec[K]) add(key K, delta int64) {
	c.cell(key).Add(delta)
}

func (c *counterVec[K]) set(key K, v int64) {
	c.cell(key).Store(v)
}

type labelledSample struct {
	labels string
	value  int64
}

func (c *counterVec[K]) snapshot(formatLabels func(K) string) []labelledSample {
	c.mu.RLock()
	out := make([]labelledSample, 0, len(c.series))
	for k, v := range c.series {
		out = append(out, labelledSample{
			labels: formatLabels(k),
			value:  v.Load(),
		})
	}
	c.mu.RUnlock()

	slices.SortFunc(out, func(a, b labelledSample) int {
		return strings.Compare(a.labels, b.labels)
	})

	return out
}

func writeCounterSection[K comparable](pw *promWriter, name, help string, vec *counterVec[K], formatLabels func(K) string) {
	writeSeriesSection(pw, name, "counter", help, vec, formatLabels)
}

func writeGaugeSection[K comparable](pw *promWriter, name, help string, vec *counterVec[K], formatLabels func(K) string) {
	writeSeriesSection(pw, name, "gauge", help, vec, formatLabels)
}

func writeSeriesSection[K comparable](pw *promWriter, name, kind, help string, vec *counterVec[K], formatLabels func(K) string) {
	samples := vec.snapshot(formatLabels)
	if len(samples) == 0 {
		return
	}

	pw.printf("# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	for _, s := range samples {
		pw.printf("%s%s %d\n", name, s.labels, s.value)
	}
}

type histSeries struct {
	buckets [10]atomic.Uint64
	count   atomic.Uint64
	sumBits atomic.Uint64
}

type histVec struct {
	mu     sync.RWMutex
	series map[string]*histSeries
}

func newHistVec() histVec {
	return histVec{series: make(map[string]*histSeries)}
}

func (h *histVec) seriesFor(source string) *histSeries {
	h.mu.RLock()
	s, ok := h.series[source]
	h.mu.RUnlock()
	if ok {
		return s
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if s, ok := h.series[source]; ok {
		return s
	}

	s = &histSeries{}
	h.series[source] = s

	return s
}

func (h *histVec) observe(source string, seconds float64) {
	s := h.seriesFor(source)

	for i, bound := range durationBuckets {
		if seconds <= bound {
			s.buckets[i].Add(1)
		}
	}

	s.count.Add(1)

	// CAS loop keeps float64 sum lock-free under concurrent crawls.
	for {
		oldBits := s.sumBits.Load()
		newBits := math.Float64bits(math.Float64frombits(oldBits) + seconds)
		if s.sumBits.CompareAndSwap(oldBits, newBits) {
			return
		}
	}
}

func (h *histVec) writePrometheus(pw *promWriter, name, help string) {
	h.mu.RLock()
	sources := make([]string, 0, len(h.series))
	for source := range h.series {
		sources = append(sources, source)
	}
	h.mu.RUnlock()

	if len(sources) == 0 {
		return
	}

	slices.Sort(sources)

	pw.printf("# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for _, source := range sources {
		s := h.seriesFor(source)
		escaped := escapeLabel(source)

		for i, bound := range durationBuckets {
			pw.printf("%s_bucket{source=\"%s\",le=\"%g\"} %d\n", name, escaped, bound, s.buckets[i].Load())
		}

		total := s.count.Load()
		pw.printf("%s_bucket{source=\"%s\",le=\"+Inf\"} %d\n", name, escaped, total)
		pw.printf("%s_sum{source=\"%s\"} %g\n", name, escaped, math.Float64frombits(s.sumBits.Load()))
		pw.printf("%s_count{source=\"%s\"} %d\n", name, escaped, total)
	}
}

var labelReplacer = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeLabel(v string) string {
	return labelReplacer.Replace(v)
}
