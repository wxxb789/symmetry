// Package egress is the daemon's single mandatory pre-emission scrubbing
// boundary. Every WS delta, SQLite outbox row, archive upload, and MCP reply
// passes through it; an absent boundary is a hard error, never a raw passthrough.
package egress

import (
	"context"
	"encoding/json"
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
// exceeds 16 KiB. Nested string/free-text fields and individual members are
// scrubbed or omitted per-field instead of collapsing the whole envelope into
// a bare JSON string placeholder.
func (b *Boundary) Envelope(raw []byte) ([]byte, scrubber.ScrubStats, error) {
	if b == nil || b.scrubber == nil {
		return nil, scrubber.ScrubStats{}, ErrUnavailable
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, scrubber.ScrubStats{}, errors.New("egress: envelope must be a valid JSON object")
	}
	var total scrubber.ScrubStats
	scrubbedValue := b.scrubEnvelopeValue(obj, &total)
	encoded, err := json.Marshal(scrubbedValue)
	if err != nil {
		return nil, total, fmt.Errorf("egress: encode scrubbed envelope: %w", err)
	}
	return encoded, total, nil
}

func (b *Boundary) scrubEnvelopeValue(value any, total *scrubber.ScrubStats) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			key := k
			if scrubbedKey, stats, err := b.Text([]byte(k)); err == nil {
				total.Add(stats)
				key = string(scrubbedKey)
			}
			out[key] = b.scrubEnvelopeValue(v, total)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = b.scrubEnvelopeValue(item, total)
		}
		return out
	case string:
		if typed == "" {
			return typed
		}
		rawStr, err := json.Marshal(typed)
		if err != nil {
			return scrubber.OmittedFieldPlaceholder
		}
		if len(rawStr) <= scrubber.MaxStructuredFieldBytes {
			scrubbed, stats := b.scrubber.ScrubStructuredPayload(rawStr)
			total.Add(stats)
			var decoded string
			if err := json.Unmarshal(scrubbed, &decoded); err == nil {
				return decoded
			}
			return scrubber.OmittedFieldPlaceholder
		}
		// Large string field (e.g. >16 KiB unified_diff or managed_patch):
		// scrub through the streaming prose scrubber so secrets are redacted
		// without breaking the enclosing envelope schema.
		scrubbed, stats, err := b.Text([]byte(typed))
		if err != nil {
			total.OmittedFields++
			return scrubber.OmittedFieldPlaceholder
		}
		total.Add(stats)
		return string(scrubbed)
	default:
		return value
	}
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
	var scrubbed []byte
	var err error
	if isJSONObject(payload) {
		scrubbed, _, err = b.Envelope(payload)
	} else {
		scrubbed, _, err = b.StructuredPayload(payload)
	}
	if err != nil {
		return fmt.Errorf("egress: withhold outbox %s: %w", id, err)
	}
	if err := outbox.EnqueueOutbox(ctx, id, kind, scrubbed); err != nil {
		return fmt.Errorf("enqueue scrubber-outbox %s: %w", id, err)
	}
	return nil
}

func isJSONObject(raw []byte) bool {
	var obj map[string]any
	return json.Unmarshal(raw, &obj) == nil && obj != nil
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
