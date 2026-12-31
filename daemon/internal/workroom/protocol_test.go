package workroom

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

func TestInvalidLiveFramesAreRejectedWithoutEffect(t *testing.T) {
	t.Parallel()
	with := func(frame map[string]any, key string, value any) map[string]any {
		frame[key] = value
		return frame
	}
	chunk := func() map[string]any {
		return map[string]any{"run_id": runID, "turn_id": "t", "chunk_seq": 1, "text": "x"}
	}
	turn := func(run string) map[string]any {
		return map[string]any{"run_id": run, "turn_id": "t", "room_seq": 0, "state_version": 0, "redaction_version": 0}
	}
	for _, tc := range []struct {
		name    string
		event   string
		payload map[string]any
	}{
		{"command with an extra field", "run:command", with(abortCommand(1), "extra", true)},
		{"command of an unknown kind", "run:command", with(abortCommand(1), "kind", "reboot")},
		{"tombstone carrying a payload", "room:event", with(tombstoneEvent(1), "payload", map[string]any{"secret": 1})},
		{"event with a zero seq", "room:event", with(messageEvent(1), "seq", 0)},
		{"chunk for a non-UUID run", "run:token_delta", with(chunk(), "run_id", "not-a-uuid")},
		{"chunk with an extra field", "run:token_delta", with(chunk(), "extra", true)},
		{"turn start for a non-UUID run", "run:turn_started", turn("not-a-uuid")},
		{"turn end for a non-UUID run", "run:turn_ended", map[string]any{"run_id": "not-a-uuid", "turn_id": "t", "outcome": "no_reply"}},
		{"state update with an extra field", "room:state_updated", map[string]any{"extra": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			relay, sink := newRelay(t)
			client := NewClient(baseURL, "token", roomID, relay, nil)
			frame := phx.Frame{Topic: topic, Event: tc.event, Payload: json.RawMessage(marshal(tc.payload))}
			if err := client.handleFrame(context.Background(), frame); err == nil {
				t.Fatal("invalid frame was accepted")
			}
			if got := sink.take(); len(got) != 0 {
				t.Fatalf("invalid frame reached the sink: %q", got)
			}
		})
	}
}
