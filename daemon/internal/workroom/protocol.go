// Package workroom is the daemon-side Phoenix workroom relay.
package workroom

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

// ErrGap reports a non-contiguous room sequence that requires replay from the cursor.
var ErrGap = errors.New("workroom replay gap")

// ErrInactiveTurn reports a token chunk for a turn the server no longer considers active.
var ErrInactiveTurn = errors.New("token chunk for inactive turn")

// ErrChunkGap reports a missing token chunk.
var ErrChunkGap = errors.New("token chunk sequence gap")

// Turn is one authoritative active turn.
type Turn struct {
	RunID  string `json:"run_id"`
	TurnID string `json:"turn_id"`
}

// Event is one durable room event or content-free tombstone.
type Event struct {
	Seq         int64           `json:"seq"`
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	SourceRunID string          `json:"source_run_id,omitempty"`
	SourceTurn  string          `json:"source_turn_id,omitempty"`
	Payload     json.RawMessage `json:"payload"`
	Redacted    string          `json:"redacted_event_id,omitempty"`
}

// Command is one server-pushed supervisory command.
type Command struct {
	RunID      string          `json:"run_id"`
	CommandSeq int64           `json:"command_seq"`
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	CoveredSeq *int64          `json:"covered_room_seq,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

// JoinResponse is the channel join reply payload.
type JoinResponse struct {
	SchemaVersion    string          `json:"schema_version"`
	Mode             string          `json:"mode"`
	WorkroomID       string          `json:"workroom_id"`
	CutSeq           int64           `json:"cut_seq"`
	RedactionVersion int64           `json:"redaction_version"`
	ActiveTurns      []Turn          `json:"active_turns"`
	Events           []roomEventWire `json:"events"`
	Snapshot         *snapshotWire   `json:"snapshot"`
}

type roomEventWire struct {
	Seq         int64           `json:"seq"`
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	SourceRunID string          `json:"source_run_id"`
	SourceTurn  string          `json:"source_turn_id"`
	Payload     json.RawMessage `json:"payload"`
	Redacted    string          `json:"redacted_event_id"`
}

func (w roomEventWire) toEvent() Event {
	return Event{
		Seq:         w.Seq,
		ID:          w.ID,
		Kind:        w.Kind,
		SourceRunID: w.SourceRunID,
		SourceTurn:  w.SourceTurn,
		Payload:     w.Payload,
		Redacted:    w.Redacted,
	}
}

type snapshotWire struct {
	RecentEvents []roomEventWire `json:"recent_events"`
}

var (
	validatorOnce syncValidator
)

type syncValidator struct {
	v   *contracts.Validator
	err error
}

func getValidator() (*contracts.Validator, error) {
	if validatorOnce.v == nil && validatorOnce.err == nil {
		validatorOnce.v, validatorOnce.err = contracts.NewValidator()
	}
	return validatorOnce.v, validatorOnce.err
}

// normalizeIntegralJSON converts exact integral JSON numbers (e.g. `2.0`) to Go int64
// so Draft 7 integral numbers decode identically into Go integer struct fields (P2-06).
func normalizeIntegralJSON(raw []byte) ([]byte, any, error) {
	if err := contracts.ScanWireJSON(raw); err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, nil, err
	}
	normalized := normalizeNumbers(value)
	reencoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, nil, err
	}
	return reencoded, normalized, nil
}

func normalizeNumbers(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[k] = normalizeNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, val := range typed {
			out[i] = normalizeNumbers(val)
		}
		return out
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return i
		}
		if f, err := typed.Float64(); err == nil {
			if math.Trunc(f) == f && f >= -9007199254740991 && f <= 9007199254740991 {
				return int64(f)
			}
			return f
		}
		return typed
	default:
		return v
	}
}

func decodeJoin(payload json.RawMessage) (JoinResponse, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(payload)
	if err != nil {
		return JoinResponse{}, fmt.Errorf("scan workroom join response: %w", err)
	}
	validator, err := getValidator()
	if err != nil {
		return JoinResponse{}, fmt.Errorf("load contract validator: %w", err)
	}
	if err := validator.Validate("workroom-join", normalizedVal); err != nil {
		return JoinResponse{}, fmt.Errorf("validate workroom join response: %w", err)
	}
	var response JoinResponse
	if err := json.Unmarshal(normalizedBytes, &response); err != nil {
		return JoinResponse{}, fmt.Errorf("decode workroom join response: %w", err)
	}
	return response, nil
}

func decodeEvent(raw json.RawMessage) (Event, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Event{}, fmt.Errorf("scan room event: %w", err)
	}
	if m, ok := normalizedVal.(map[string]any); ok && m["kind"] != "quarantined_tombstone" {
		validator, err := getValidator()
		if err != nil {
			return Event{}, fmt.Errorf("load contract validator: %w", err)
		}
		if err := validator.Validate("room-event", normalizedVal); err != nil {
			return Event{}, fmt.Errorf("validate room event: %w", err)
		}
	}
	var wire roomEventWire
	if err := json.Unmarshal(normalizedBytes, &wire); err != nil {
		return Event{}, fmt.Errorf("decode room event: %w", err)
	}
	if wire.Seq < 1 {
		return Event{}, fmt.Errorf("room event seq %d is not positive", wire.Seq)
	}
	return wire.toEvent(), nil
}
