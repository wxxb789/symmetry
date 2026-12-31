package copilot_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
)

const streamSession = "0c0a0000-0000-4000-8000-000000000051"

func parse(t *testing.T, frame string) (harness.StreamEvent, bool) {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal([]byte(frame), &raw); err != nil {
		t.Fatal(err)
	}
	return copilot.New().ParseStreamEvent(raw)
}

func TestPromptStreamMapsToTurnEvents(t *testing.T) {
	t.Parallel()
	const (
		none = harness.StreamEventNone
		item = harness.StreamEventItem
	)
	want := []harness.StreamEvent{
		{Kind: harness.StreamEventSessionStarted, SessionID: streamSession},
		{Kind: none},
		{Kind: harness.StreamEventTurnStarted, OpenTurn: true},
		{Kind: item, ReplyText: "Checking.", ToolNames: []string{"bash"}, ToolUse: true},
		{Kind: item, ToolNames: []string{"bash"}, ToolUse: true},
		{Kind: item, ToolUse: true},
		{Kind: item, ReplyText: "Fixed."},
		{Kind: none},
		{Kind: none},
		{Kind: harness.StreamEventResult, SessionID: streamSession, Succeeded: true},
	}
	frames := fixture(t, "jsonl-stream.jsonl")
	if len(frames) != len(want) {
		t.Fatalf("frames = %d, want %d", len(frames), len(want))
	}
	for i, frame := range frames {
		got, recognized := parse(t, frame)
		if !recognized || !reflect.DeepEqual(got, want[i]) {
			t.Errorf("frame %d = %+v (recognized %v), want %+v", i, got, recognized, want[i])
		}
	}
}

func TestStreamFrames(t *testing.T) {
	t.Parallel()
	item := harness.StreamEvent{Kind: harness.StreamEventItem}
	failed := harness.StreamEvent{Kind: harness.StreamEventTurnFailed}
	cases := map[string]struct {
		frame string
		want  harness.StreamEvent
	}{
		"MCP effects are unknown": {
			`{"type":"assistant.message","data":{"toolRequests":[{"name":"create_issue","mcpServerName":"github"},{"name":"view"}]}}`,
			harness.StreamEvent{Kind: item.Kind, ToolUse: true, UnknownToolEffect: true, ToolNames: []string{"create_issue"}},
		},
		"subagent text is not the reply": {`{"type":"assistant.message","data":{"content":"sub","parentToolCallId":"c"}}`, item},
		"top-level session": {
			`{"type":"assistant.message","sessionId":"s1","data":{}}`,
			harness.StreamEvent{Kind: item.Kind, SessionID: "s1"},
		},
		"session inside data": {
			`{"type":"tool.execution_start","data":{"sessionId":"s1","toolName":"bash"}}`,
			harness.StreamEvent{Kind: item.Kind, SessionID: "s1", ToolUse: true, ToolNames: []string{"bash"}},
		},
		"session.error":      {`{"type":"session.error","data":{}}`, failed},
		"error":              {`{"type":"error","data":{}}`, failed},
		"model.call_failure": {`{"type":"model.call_failure","data":{}}`, failed},
		"abort":              {`{"type":"abort","data":{}}`, failed},
		"non-zero exit":      {`{"type":"result","exitCode":1}`, harness.StreamEvent{Kind: harness.StreamEventResult}},
	}
	for name, c := range cases {
		got, recognized := parse(t, c.frame)
		if !recognized || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v (recognized %v), want %+v", name, got, recognized, c.want)
		}
	}
	if got, recognized := parse(t, `{"type":"unknown.frame"}`); recognized {
		t.Errorf("unknown frame recognized: %+v", got)
	}
}
