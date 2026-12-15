// Package sink delivers events to their destinations.
//
// Delivery is at-least-once per sink: Fanout reports which sinks accepted each
// event and which failed, allowing the caller to mark the article seen while
// persisting only failed (article, sink) pairs into the outbox.
package sink

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/news"
)

// Sink delivers one pre-encoded event to one destination.
type Sink interface {
	// Name identifies the sink in logs, metrics, outbox records, and Results.
	Name() string
	// Send delivers one event. Implementations must be safe for concurrent use.
	Send(ctx context.Context, evt news.EncodedEvent) error
}

// BatchSink is an optional interface for sinks that deliver a slice of events
// in fewer RPC or HTTP round trips while returning per-item errors.
type BatchSink interface {
	Sink
	SendBatch(ctx context.Context, evts []news.EncodedEvent) []error
}

// Result reports the outcome of fanning one event out across all active sinks.
type Result struct {
	// Delivered names the sinks that accepted the event.
	Delivered []string
	// Failed maps a sink name to the error it returned.
	Failed map[string]error
}

// OK reports whether every configured sink accepted the event.
func (r Result) OK() bool {
	return len(r.Failed) == 0 && len(r.Delivered) > 0
}

// Err joins the failures, or returns nil when there were none. Callers must
// gate delivery on OK, not on Err returning nil.
func (r Result) Err() error {
	if len(r.Failed) == 0 {
		return nil
	}

	errs := make([]error, 0, len(r.Failed))
	for name, err := range r.Failed {
		errs = append(errs, fmt.Errorf("sink %s: %w", name, err))
	}

	return errors.Join(errs...)
}

// Fanout delivers events across every enabled sink.
type Fanout struct {
	sinks  []Sink
	byName map[string]Sink
	log    *slog.Logger
}

// NewFanout returns a fan-out over sinks, ignoring nil entries.
func NewFanout(sinks []Sink, log *slog.Logger) *Fanout {
	if log == nil {
		log = slog.Default()
	}

	kept := make([]Sink, 0, len(sinks))
	byName := make(map[string]Sink, len(sinks))
	for _, s := range sinks {
		if s != nil {
			kept = append(kept, s)
			byName[s.Name()] = s
		}
	}

	return &Fanout{sinks: kept, byName: byName, log: log}
}

// Len returns the number of active sinks.
func (f *Fanout) Len() int { return len(f.sinks) }

// Has reports whether an active sink with id exists.
func (f *Fanout) Has(id string) bool {
	_, ok := f.byName[id]
	return ok
}

// Send marshals evt once and delivers it to every active sink.
func (f *Fanout) Send(ctx context.Context, evt news.Event) Result {
	if len(f.sinks) == 0 {
		return Result{}
	}

	enc, err := news.EncodeEvent(evt)
	if err != nil {
		failed := make(map[string]error, len(f.sinks))
		for _, s := range f.sinks {
			failed[s.Name()] = err
		}
		return Result{Failed: failed}
	}

	return f.SendEncoded(ctx, enc)
}

// SendEncoded delivers a pre-marshaled event to every active sink.
func (f *Fanout) SendEncoded(ctx context.Context, enc news.EncodedEvent) Result {
	if len(f.sinks) == 0 {
		return Result{}
	}

	if len(f.sinks) == 1 {
		s := f.sinks[0]
		err := s.Send(ctx, enc)
		if err == nil {
			return Result{Delivered: []string{s.Name()}}
		}

		f.logRejected(ctx, s.Name(), enc.Event, err)
		return Result{Failed: map[string]error{s.Name(): err}}
	}

	return f.SendBatch(ctx, []news.EncodedEvent{enc})[0]
}

// SendBatch delivers evts across every active sink concurrently and returns one
// Result per event in input order.
func (f *Fanout) SendBatch(ctx context.Context, evts []news.EncodedEvent) []Result {
	if len(evts) == 0 {
		return nil
	}

	results := make([]Result, len(evts))
	if len(f.sinks) == 0 {
		return results
	}

	perSink := make([][]error, len(f.sinks))
	if len(f.sinks) == 1 {
		perSink[0] = deliverToSink(ctx, f.sinks[0], evts)
	} else {
		var wg sync.WaitGroup
		for si, s := range f.sinks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				perSink[si] = deliverToSink(ctx, s, evts)
			}()
		}
		wg.Wait()
	}

	for ei, enc := range evts {
		res := Result{Delivered: make([]string, 0, len(f.sinks))}
		for si, s := range f.sinks {
			err := perSink[si][ei]
			if err == nil {
				res.Delivered = append(res.Delivered, s.Name())
				continue
			}
			if res.Failed == nil {
				res.Failed = make(map[string]error, len(f.sinks))
			}
			res.Failed[s.Name()] = err
			f.logRejected(ctx, s.Name(), enc.Event, err)
		}
		results[ei] = res
	}

	return results
}

// SendSink delivers evts to a single named sink for outbox retries. It returns
// false when no active sink matches sinkID.
func (f *Fanout) SendSink(ctx context.Context, sinkID string, evts []news.EncodedEvent) ([]error, bool) {
	s, ok := f.byName[sinkID]
	if !ok {
		return nil, false
	}
	if len(evts) == 0 {
		return nil, true
	}

	return deliverToSink(ctx, s, evts), true
}

func (f *Fanout) logRejected(ctx context.Context, sinkName string, evt news.Event, err error) {
	f.log.WarnContext(ctx, "sink rejected event",
		"sink", sinkName,
		"source_id", evt.SourceID,
		"article_id", evt.Article.ID,
		"error", err,
	)
}

func deliverToSink(ctx context.Context, s Sink, evts []news.EncodedEvent) []error {
	if bs, ok := s.(BatchSink); ok {
		errs := bs.SendBatch(ctx, evts)
		if len(errs) == len(evts) {
			return errs
		}

		normalized := make([]error, len(evts))
		for i := range normalized {
			if i < len(errs) {
				normalized[i] = errs[i]
			} else {
				normalized[i] = errors.New("sink batch returned incomplete status slice")
			}
		}
		return normalized
	}

	if len(evts) == 1 {
		return []error{s.Send(ctx, evts[0])}
	}

	errs := make([]error, len(evts))
	var wg sync.WaitGroup
	for i, evt := range evts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Send(ctx, evt)
		}()
	}
	wg.Wait()

	return errs
}
