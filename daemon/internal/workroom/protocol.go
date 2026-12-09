// Package workroom is the daemon-side Phoenix workroom relay.
package workroom

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sync"
	"time"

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
	uuidPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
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

func decodeEvent(raw json.RawMessage) (Event, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Event{}, fmt.Errorf("scan room event: %w", err)
	}
	m, ok := normalizedVal.(map[string]any)
	if !ok {
		return Event{}, errors.New("room event must be a JSON object")
	}

	if m["kind"] == "quarantined_tombstone" {
		// P2-06: Validate live tombstones with the exact same strict contract as workroom-join.schema.json!
		if err := validateTombstoneObject(m); err != nil {
			return Event{}, fmt.Errorf("validate quarantined tombstone: %w", err)
		}
	} else {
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

// validateTombstoneObject enforces the exact `quarantined_tombstone` definition from
// `contracts/v2/workroom-join.schema.json` (additionalProperties: false, required seq/id/kind/redacted_event_id/occurred_at).
func validateTombstoneObject(m map[string]any) error {
	allowed := map[string]bool{
		"seq": true, "id": true, "kind": true, "redacted_event_id": true, "occurred_at": true,
	}
	for k := range m {
		if !allowed[k] {
			return fmt.Errorf("unexpected tombstone field %q", k)
		}
	}
	seq, ok := m["seq"].(int64)
	if !ok || seq < 1 || seq > 9007199254740991 {
		return errors.New("tombstone seq must be a positive integer")
	}
	id, ok := m["id"].(string)
	if !ok || !uuidPattern.MatchString(id) {
		return errors.New("tombstone id must be a UUID")
	}
	redactedID, ok := m["redacted_event_id"].(string)
	if !ok || !uuidPattern.MatchString(redactedID) {
		return errors.New("tombstone redacted_event_id must be a UUID")
	}
	occurredAt, ok := m["occurred_at"].(string)
	if !ok {
		return errors.New("tombstone occurred_at must be a timestamp string")
	}
	if _, err := time.Parse(time.RFC3339Nano, occurredAt); err != nil {
		return fmt.Errorf("tombstone occurred_at invalid: %w", err)
	}
	return nil
}

// decodeCommand scans and validates a live `run:command` payload through the strict wire scanner
// and `run-command.schema.json` contract validator (P2-06).
func decodeCommand(raw json.RawMessage) (Command, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Command{}, fmt.Errorf("scan run command: %w", err)
	}
	m, ok := normalizedVal.(map[string]any)
	if !ok {
		return Command{}, errors.New("run command must be a JSON object")
	}

	// Build the canonical schema object (Channel omits schema_version & includes id) and validate
	// through run-command.schema.json while preserving strict field checks.
	schemaObj := map[string]any{
		"schema_version": "symmetry.v2.run_command",
		"run_id":         m["run_id"],
		"command_seq":    m["command_seq"],
		"kind":           m["kind"],
		"payload":        m["payload"],
	}
	if covered, hasCovered := m["covered_room_seq"]; hasCovered && covered != nil {
		schemaObj["covered_room_seq"] = covered
	}
	validator, err := getValidator()
	if err != nil {
		return Command{}, fmt.Errorf("load contract validator: %w", err)
	}
	if err := validator.Validate("run-command", schemaObj); err != nil {
		return Command{}, fmt.Errorf("validate run command: %w", err)
	}

	var cmd Command
	if err := json.Unmarshal(normalizedBytes, &cmd); err != nil {
		return Command{}, fmt.Errorf("decode run command: %w", err)
	}
	if cmd.ID == "" {
		return Command{}, errors.New("run command is missing id")
	}
	return cmd, nil
}

// decodeChunk scans and strictly validates a live `run:token_delta` chunk frame (P2-06).
func decodeChunk(raw json.RawMessage) (runID, turnID string, chunkSeq int64, text string, err error) {
	_, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return "", "", 0, "", fmt.Errorf("scan token chunk: %w", err)
	}
	m, ok := normalizedVal.(map[string]any)
	if !ok {
		return "", "", 0, "", errors.New("token chunk must be a JSON object")
	}
	rID, ok := m["run_id"].(string)
	if !ok || rID == "" {
		return "", "", 0, "", errors.New("token chunk missing run_id")
	}
	tID, ok := m["turn_id"].(string)
	if !ok || tID == "" {
		return "", "", 0, "", errors.New("token chunk missing turn_id")
	}
	seq, ok := m["chunk_seq"].(int64)
	if !ok || seq < 1 {
		return "", "", 0, "", errors.New("token chunk chunk_seq must be a positive integer")
	}
	txt, ok := m["text"].(string)
	if !ok {
		return "", "", 0, "", errors.New("token chunk text must be a string")
	}
	return rID, tID, seq, txt, nil
}

// decodeTurnStarted scans and strictly validates a live `run:turn_started` frame (P2-06).
func decodeTurnStarted(raw json.RawMessage) (Turn, error) {
	normalizedBytes, normalizedVal, err := normalizeIntegralJSON(raw)
	if err != nil {
		return Turn{}, fmt.Errorf("scan turn start: %w", err)
	}
	if _, ok := normalizedVal.(map[string]any); !ok {
		return Turn{}, errors.New("turn start must be a JSON object")
	}
	var started Turn
	if err := json.Unmarshal(normalizedBytes, &started); err != nil {
		return Turn{}, fmt.Errorf("decode turn start: %w", err)
	}
	if started.RunID == "" || started.TurnID == "" {
		return Turn{}, errors.New("turn start is missing identity")
	}
	return started, nil
}
