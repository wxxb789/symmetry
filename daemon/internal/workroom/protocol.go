// Package workroom is the daemon-side Phoenix workroom relay.
package workroom

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"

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
	validatorMu   sync.Mutex
	validatorOnce syncValidator
)

type syncValidator struct {
	v   *contracts.Validator
	err error
}

func getValidator() (*contracts.Validator, error) {
	validatorMu.Lock()
	defer validatorMu.Unlock()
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

func validateLiveFrame(event string, normalizedPayload any) error {
	validator, err := getValidator()
	if err != nil {
		return fmt.Errorf("load contract validator: %w", err)
	}
	return validator.Validate("workroom-live-frame", map[string]any{
		"event":   event,
		"payload": normalizedPayload,
	})
}

func decodeEvent(raw json.RawMessage) (Event, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Event{}, fmt.Errorf("scan room event: %w", err)
	}
	// P2-06: Validate EVERY live room:event (both room_event and quarantined_tombstone)
	// directly against the shared Draft 7 `workroom-live-frame` schema without pre-projection.
	if err := validateLiveFrame("room:event", normalizedVal); err != nil {
		return Event{}, fmt.Errorf("validate room event: %w", err)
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

// decodeCommand scans and validates a live `run:command` payload through the strict wire scanner
// and shared Draft 7 `workroom-live-frame` schema WITHOUT pre-projecting fields (P2-06).
func decodeCommand(raw json.RawMessage) (Command, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Command{}, fmt.Errorf("scan run command: %w", err)
	}
	if err := validateLiveFrame("run:command", normalizedVal); err != nil {
		return Command{}, fmt.Errorf("validate run command: %w", err)
	}

	var cmd Command
	if err := json.Unmarshal(normalizedBytes, &cmd); err != nil {
		return Command{}, fmt.Errorf("decode run command: %w", err)
	}
	return cmd, nil
}

// decodeChunk scans and strictly validates a live `run:token_delta` chunk frame against
// the shared Draft 7 `workroom-live-frame` schema (P2-06).
func decodeChunk(raw json.RawMessage) (runID, turnID string, chunkSeq int64, text string, incarnation int64, reset, invalidated bool, err error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return "", "", 0, "", 0, false, false, fmt.Errorf("scan token chunk: %w", err)
	}
	if err := validateLiveFrame("run:token_delta", normalizedVal); err != nil {
		return "", "", 0, "", 0, false, false, fmt.Errorf("validate token chunk: %w", err)
	}
	var wire struct {
		RunID               string `json:"run_id"`
		TurnID              string `json:"turn_id"`
		ChunkSeq            int64  `json:"chunk_seq"`
		Text                string `json:"text"`
		ProducerIncarnation int64  `json:"producer_incarnation"`
		Reset               bool   `json:"reset"`
		Invalidated         bool   `json:"invalidated"`
	}
	if err := json.Unmarshal(normalizedBytes, &wire); err != nil {
		return "", "", 0, "", 0, false, false, fmt.Errorf("decode token chunk: %w", err)
	}
	return wire.RunID, wire.TurnID, wire.ChunkSeq, wire.Text, wire.ProducerIncarnation, wire.Reset, wire.Invalidated, nil
}

// decodeTurnStarted scans and strictly validates a live `run:turn_started` frame against
// the shared Draft 7 `workroom-live-frame` schema (P2-06).
func decodeTurnStarted(raw json.RawMessage) (Turn, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Turn{}, fmt.Errorf("scan turn start: %w", err)
	}
	if err := validateLiveFrame("run:turn_started", normalizedVal); err != nil {
		return Turn{}, fmt.Errorf("validate turn start: %w", err)
	}
	var started Turn
	if err := json.Unmarshal(normalizedBytes, &started); err != nil {
		return Turn{}, fmt.Errorf("decode turn start: %w", err)
	}
	return started, nil
}

// decodeTurnEnded scans and strictly validates a live `run:turn_ended` frame against
// the shared Draft 7 `workroom-live-frame` schema.
func decodeTurnEnded(raw json.RawMessage) (Turn, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Turn{}, fmt.Errorf("scan turn end: %w", err)
	}
	if err := validateLiveFrame("run:turn_ended", normalizedVal); err != nil {
		return Turn{}, fmt.Errorf("validate turn end: %w", err)
	}
	var ended Turn
	if err := json.Unmarshal(normalizedBytes, &ended); err != nil {
		return Turn{}, fmt.Errorf("decode turn end: %w", err)
	}
	return ended, nil
}

// decodeDiffUpdated scans and strictly validates a live `room:diff_updated` frame against
// the shared Draft 7 `workroom-live-frame` schema (P2-06, P2-09).
func decodeDiffUpdated(raw json.RawMessage) error {
	_, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return fmt.Errorf("scan diff update: %w", err)
	}
	if err := validateLiveFrame("room:diff_updated", normalizedVal); err != nil {
		return fmt.Errorf("validate diff update: %w", err)
	}
	return nil
}
