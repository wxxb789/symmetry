// Package workroom is the daemon-side Phoenix workroom relay.
package workroom

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrGap reports a non-contiguous room sequence that requires replay from the cursor.
var ErrGap = errors.New("workroom replay gap")

// ErrInactiveTurn reports a token chunk for a turn the server no longer considers active.
var ErrInactiveTurn = errors.New("token chunk for inactive turn")

// ErrChunkGap reports a missing token chunk.
var ErrChunkGap = errors.New("token chunk sequence gap")

// ErrCommandConflict reports a reused command sequence with a different identity.
var ErrCommandConflict = errors.New("run command identity conflict")

// Turn is one authoritative active turn.
type Turn struct {
	RunID  string `json:"run_id"`
	TurnID string `json:"turn_id"`
}

// Event is one durable room event or content-free tombstone.
type Event struct {
	Seq      int64           `json:"seq"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Payload  json.RawMessage `json:"payload"`
	Redacted string          `json:"redacted_event_id,omitempty"`
}

// Command is one server-pushed supervisory command.
type Command struct {
	RunID      string          `json:"run_id"`
	CommandSeq int64           `json:"command_seq"`
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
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
	Seq      int64           `json:"seq"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Payload  json.RawMessage `json:"payload"`
	Redacted string          `json:"redacted_event_id"`
}

type snapshotWire struct {
	RecentEvents []roomEventWire `json:"recent_events"`
}

func decodeJoin(payload json.RawMessage) (JoinResponse, error) {
	var response JoinResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return JoinResponse{}, fmt.Errorf("decode workroom join response: %w", err)
	}
	if response.SchemaVersion != "symmetry.v2.workroom_join" {
		return JoinResponse{}, fmt.Errorf("unexpected workroom join schema %q", response.SchemaVersion)
	}
	switch response.Mode {
	case "snapshot", "delta":
	default:
		return JoinResponse{}, fmt.Errorf("unexpected workroom join mode %q", response.Mode)
	}
	return response, nil
}

func decodeEvent(raw json.RawMessage) (Event, error) {
	var wire roomEventWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Event{}, fmt.Errorf("decode room event: %w", err)
	}
	if wire.Seq < 1 {
		return Event{}, fmt.Errorf("room event seq %d is not positive", wire.Seq)
	}
	return Event{Seq: wire.Seq, ID: wire.ID, Kind: wire.Kind, Payload: wire.Payload, Redacted: wire.Redacted}, nil
}
