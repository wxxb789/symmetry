// Package egress is the daemon's single mandatory pre-emission scrubbing
// boundary. Every WS delta, SQLite outbox row, archive upload, and MCP reply
// passes through it; an absent boundary is a hard error, never a raw passthrough.
package egress

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

// ErrUnavailable reports a missing boundary, scrubber, or stream. Callers must
// withhold the payload instead of emitting it unscrubbed.
var ErrUnavailable = errors.New("egress: scrubbing boundary is unavailable")

// Outbox is the durable effect sink the boundary writes through.
type Outbox interface {
	EnqueueOutbox(ctx context.Context, id, kind string, payload []byte) error
}

// Boundary scrubs structured payloads and streaming prose before emission.
type Boundary struct {
	registry *scrubber.Registry
	scrubber *scrubber.Scrubber
}

// New returns a boundary bound to one credential registry snapshot source.
func New(registry *scrubber.Registry) *Boundary {
	if registry == nil {
		return nil
	}
	return &Boundary{registry: registry, scrubber: scrubber.New(registry)}
}

// Register installs credential values that later payloads must redact. It is
// the preload step every launch path performs before process output exists.
func (b *Boundary) Register(values []string) error {
	if b == nil || b.registry == nil {
		return ErrUnavailable
	}
	if err := b.registry.Replace(values); err != nil {
		return fmt.Errorf("egress: register credential values: %w", err)
	}
	return nil
}

// StructuredPayload scrubs one complete JSON document. Unparseable or
// oversized nested fields are omitted wholesale by the underlying scrubber.
func (b *Boundary) StructuredPayload(raw []byte) ([]byte, scrubber.ScrubStats, error) {
	if b == nil || b.scrubber == nil {
		return nil, scrubber.ScrubStats{}, ErrUnavailable
	}
	scrubbed, stats := b.scrubber.ScrubStructuredPayload(raw)
	return scrubbed, stats, nil
}

// Envelope scrubs one JSON transport envelope (such as an HTTP heartbeat,
// worktree registration, or merge proposal) while preserving the top-level
// JSON object structure and wire schema even when the combined envelope
// exceeds 16 KiB. It enforces strict UTF-8 JSON (rejecting duplicate keys and
// malformed encodings), sensitive-key redaction, exact numeric credential
// redaction, and per-field 16 KiB withholding.
func (b *Boundary) Envelope(raw []byte) ([]byte, scrubber.ScrubStats, error) {
	if b == nil || b.scrubber == nil {
		return nil, scrubber.ScrubStats{}, ErrUnavailable
	}
	encoded, stats, err := b.scrubber.ScrubEnvelopeJSON(raw)
	if err != nil {
		return nil, stats, fmt.Errorf("egress: envelope must be strict UTF-8 JSON object: %w", err)
	}
	return encoded, stats, nil
}

// Text scrubs a one-shot prose payload (a log line or archive excerpt). An
// unresolved tail is withheld rather than emitted raw.
func (b *Boundary) Text(raw []byte) ([]byte, scrubber.ScrubStats, error) {
	if b == nil || b.scrubber == nil {
		return nil, scrubber.ScrubStats{}, ErrUnavailable
	}
	stream := b.scrubber.NewStream()
	emitted, stats := stream.Feed(raw)
	tail, tailStats := stream.FlushIncomplete()
	stats.Add(tailStats)
	return append(emitted, tail...), stats, nil
}

// EnqueueOutbox scrubs a structured payload before it becomes durable. A
// payload that is not a complete JSON value is withheld, never persisted raw.
func (b *Boundary) EnqueueOutbox(ctx context.Context, outbox Outbox, id, kind string, payload []byte) error {
	if outbox == nil {
		return errors.New("egress: outbox is required")
	}
	if b == nil || b.scrubber == nil {
		return fmt.Errorf("egress: withhold outbox %s: %w", id, ErrUnavailable)
	}
	scrubbed, _, err := b.Envelope(payload)
	if err != nil {
		scrubbed, _, err = b.StructuredPayload(payload)
		if err != nil {
			return fmt.Errorf("egress: withhold outbox %s: %w", id, err)
		}
	}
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
func (b *Boundary) NewStream() (*Stream, error) {
	if b == nil || b.scrubber == nil {
		return nil, ErrUnavailable
	}
	stream := b.scrubber.NewStream()
	if stream == nil {
		return nil, ErrUnavailable
	}
	return &Stream{stream: stream}, nil
}

// Delta consumes one arbitrary chunk and returns only emit-safe bytes.
func (s *Stream) Delta(chunk []byte) ([]byte, scrubber.ScrubStats, error) {
	if s == nil || s.stream == nil {
		return nil, scrubber.ScrubStats{}, ErrUnavailable
	}
	emitted, stats := s.stream.Feed(chunk)
	return emitted, stats, nil
}

// Pending reports the withheld candidate byte count.
func (s *Stream) Pending() int {
	if s == nil || s.stream == nil {
		return 0
	}
	return s.stream.PendingBytes()
}

// Close flushes the unresolved tail at a lifecycle boundary. A shutdown close
// withholds the tail entirely.
func (s *Stream) Close(shutdown bool) ([]byte, scrubber.ScrubStats, error) {
	if s == nil || s.stream == nil {
		return nil, scrubber.ScrubStats{}, ErrUnavailable
	}
	if shutdown {
		tail, stats := s.stream.FlushOnShutdown()
		return tail, stats, nil
	}
	tail, stats := s.stream.FlushIncomplete()
	return tail, stats, nil
}

// Total reports cumulative stream scrub actions.
func (s *Stream) Total() scrubber.ScrubStats {
	if s == nil || s.stream == nil {
		return scrubber.ScrubStats{}
	}
	return s.stream.Total()
}
