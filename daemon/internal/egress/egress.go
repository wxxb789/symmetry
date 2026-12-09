// Package egress is the daemon's single pre-emission scrubbing boundary. Every
// WS delta, SQLite outbox row, archive upload, and MCP reply passes through it.
package egress

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

// Outbox is the durable effect sink the boundary writes through.
type Outbox interface {
	EnqueueOutbox(ctx context.Context, id, kind string, payload []byte) error
}

// Boundary scrubs structured payloads and streaming prose before emission.
type Boundary struct {
	scrubber *scrubber.Scrubber
}

// New returns a boundary bound to one credential registry snapshot source.
func New(registry *scrubber.Registry) *Boundary {
	return &Boundary{scrubber: scrubber.New(registry)}
}

// StructuredPayload scrubs one complete JSON document. Unparseable or
// oversized nested fields are omitted wholesale by the underlying scrubber.
func (b *Boundary) StructuredPayload(raw []byte) ([]byte, scrubber.ScrubStats) {
	if b == nil || b.scrubber == nil {
		return append([]byte(nil), raw...), scrubber.ScrubStats{}
	}
	return b.scrubber.ScrubStructuredPayload(raw)
}

// Text scrubs a one-shot prose payload (a log line or archive excerpt). An
// unresolved tail is withheld rather than emitted raw.
func (b *Boundary) Text(raw []byte) ([]byte, scrubber.ScrubStats) {
	if b == nil || b.scrubber == nil {
		return append([]byte(nil), raw...), scrubber.ScrubStats{}
	}
	stream := b.scrubber.NewStream()
	emitted, stats := stream.Feed(raw)
	tail, tailStats := stream.FlushIncomplete()
	stats.Add(tailStats)
	return append(emitted, tail...), stats
}

// EnqueueOutbox scrubs a structured payload before it becomes durable. A
// payload that is not a complete JSON value is withheld, never persisted raw.
func (b *Boundary) EnqueueOutbox(ctx context.Context, outbox Outbox, id, kind string, payload []byte) error {
	if outbox == nil {
		return errors.New("egress: outbox is required")
	}
	scrubbed, _ := b.StructuredPayload(payload)
	if err := outbox.EnqueueOutbox(ctx, id, kind, scrubbed); err != nil {
		return fmt.Errorf("enqueue scrubber-outbox %s: %w", id, err)
	}
	return nil
}

// Stream scrubs one live prose stream (WS deltas). It withholds any unresolved
// candidate across chunk boundaries.
type Stream struct {
	stream *scrubber.StreamScrubber
}

// NewStream opens a scrubbing stream.
func (b *Boundary) NewStream() *Stream {
	if b == nil || b.scrubber == nil {
		return &Stream{}
	}
	return &Stream{stream: b.scrubber.NewStream()}
}

// Delta consumes one arbitrary chunk and returns only emit-safe bytes.
func (s *Stream) Delta(chunk []byte) ([]byte, scrubber.ScrubStats) {
	if s == nil || s.stream == nil {
		return append([]byte(nil), chunk...), scrubber.ScrubStats{}
	}
	return s.stream.Feed(chunk)
}

// Pending reports the withheld candidate byte count.
func (s *Stream) Pending() int {
	if s == nil || s.stream == nil {
		return 0
	}
	return s.stream.PendingBytes()
}

// Close withholds any unresolved tail, including on a daemon restart.
func (s *Stream) Close(shutdown bool) ([]byte, scrubber.ScrubStats) {
	if s == nil || s.stream == nil {
		return nil, scrubber.ScrubStats{}
	}
	if shutdown {
		return s.stream.FlushOnShutdown()
	}
	return s.stream.FlushIncomplete()
}

// Total reports cumulative stream scrub actions.
func (s *Stream) Total() scrubber.ScrubStats {
	if s == nil || s.stream == nil {
		return scrubber.ScrubStats{}
	}
	return s.stream.Total()
}
