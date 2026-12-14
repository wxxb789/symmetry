package copilot

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

func TestParseStreamEventGoldenSequence(t *testing.T) {
	objects := jsonObjects(t, fixtureLines(t, "jsonl-stream.jsonl"))
	adapter := New()
	type want struct {
		kind          harness.StreamEventKind
		sessionID     string
		openTurn      bool
		reply         string
		toolNames     []string
		unknownEffect bool
		toolUse       bool
		succeeded     bool
	}
	wants := []want{
		{kind: harness.StreamEventSessionStarted, sessionID: "0c0a0000-0000-4000-8000-000000000051"},
		{kind: harness.StreamEventNone},
		{kind: harness.StreamEventTurnStarted, openTurn: true},
		{kind: harness.StreamEventItem, reply: "Checking.", toolNames: []string{"bash"}, toolUse: true},
		{kind: harness.StreamEventItem, toolNames: []string{"bash"}, toolUse: true},
		{kind: harness.StreamEventItem, toolUse: true},
		{kind: harness.StreamEventItem, reply: "Fixed."},
		{kind: harness.StreamEventNone},
		{kind: harness.StreamEventNone},
		{kind: harness.StreamEventResult, sessionID: "0c0a0000-0000-4000-8000-000000000051", succeeded: true},
	}
	if len(objects) != len(wants) {
		t.Fatalf("frames = %d, wants = %d", len(objects), len(wants))
	}
	for index, object := range objects {
		event, recognized := adapter.ParseStreamEvent(object)
		if !recognized {
			t.Fatalf("frame %d not recognized: %v", index, object)
		}
		expected := wants[index]
		if event.Kind != expected.kind {
			t.Fatalf("frame %d kind = %v, want %v", index, event.Kind, expected.kind)
		}
		if expected.sessionID != "" && event.SessionID != expected.sessionID {
			t.Fatalf("frame %d session = %q, want %q", index, event.SessionID, expected.sessionID)
		}
		if event.OpenTurn != expected.openTurn {
			t.Fatalf("frame %d open turn = %v", index, event.OpenTurn)
		}
		if event.ReplyText != expected.reply {
			t.Fatalf("frame %d reply = %q, want %q", index, event.ReplyText, expected.reply)
		}
		if event.ToolUse != expected.toolUse {
			t.Fatalf("frame %d tool use = %v", index, event.ToolUse)
		}
		if event.UnknownToolEffect != expected.unknownEffect {
			t.Fatalf("frame %d unknown effect = %v", index, event.UnknownToolEffect)
		}
		if !sameStrings(event.ToolNames, expected.toolNames) {
			t.Fatalf("frame %d tool names = %v, want %v", index, event.ToolNames, expected.toolNames)
		}
		if expected.kind == harness.StreamEventResult && event.Succeeded != expected.succeeded {
			t.Fatalf("frame %d succeeded = %v", index, event.Succeeded)
		}
	}
}

func TestParseStreamEventRejectsUnauthenticatedAndMCPToolEffects(t *testing.T) {
	adapter := New()
	event, recognized := adapter.ParseStreamEvent(map[string]any{
		"type": "assistant.message",
		"data": map[string]any{
			"content": "calling",
			"toolRequests": []any{
				map[string]any{"name": "create_issue", "mcpServerName": "github"},
				map[string]any{"name": "view"},
			},
		},
	})
	if !recognized {
		t.Fatal("assistant.message not recognized")
	}
	if !event.UnknownToolEffect || !event.ToolUse {
		t.Fatalf("MCP tool effect not marked unknown: %+v", event)
	}
	if !sameStrings(event.ToolNames, []string{"create_issue"}) {
		t.Fatalf("MCP tool names = %v", event.ToolNames)
	}
	subagent, recognized := adapter.ParseStreamEvent(map[string]any{
		"type": "assistant.message",
		"data": map[string]any{"content": "sub reply", "parentToolCallId": "call-task"},
	})
	if !recognized {
		t.Fatal("subagent assistant.message not recognized")
	}
	if subagent.ReplyText != "" {
		t.Fatalf("subagent reply leaked as parent reply: %q", subagent.ReplyText)
	}

	correlatedMsg, recognized := adapter.ParseStreamEvent(map[string]any{
		"type":      "assistant.message",
		"sessionId": "0c0a0000-0000-4000-8000-000000000051",
		"data":      map[string]any{"content": "ok"},
	})
	if !recognized || correlatedMsg.SessionID != "0c0a0000-0000-4000-8000-000000000051" {
		t.Fatalf("assistant.message dropped sessionId: %+v", correlatedMsg)
	}
	correlatedTool, recognized := adapter.ParseStreamEvent(map[string]any{
		"type": "tool.execution_start",
		"data": map[string]any{"sessionId": "0c0a0000-0000-4000-8000-000000000051", "toolName": "bash"},
	})
	if !recognized || correlatedTool.SessionID != "0c0a0000-0000-4000-8000-000000000051" {
		t.Fatalf("tool.execution_start dropped sessionId: %+v", correlatedTool)
	}
}

func TestParseStreamEventFailureAndResultVerdicts(t *testing.T) {
	adapter := New()
	for _, frame := range []map[string]any{
		{"type": "session.error", "data": map[string]any{"errorType": "rate_limit", "message": "slow down"}},
		{"type": "error", "data": map[string]any{"message": "failed"}},
		{"type": "model.call_failure", "data": map[string]any{"outcome": "error"}},
		{"type": "abort", "data": map[string]any{"reason": "user_initiated"}},
	} {
		event, recognized := adapter.ParseStreamEvent(frame)
		if !recognized || event.Kind != harness.StreamEventTurnFailed {
			t.Fatalf("failure frame = %+v, recognized=%v", event, recognized)
		}
	}
	result, recognized := adapter.ParseStreamEvent(map[string]any{
		"type": "result", "sessionId": "0c0a0000-0000-4000-8000-000000000051", "exitCode": 1,
	})
	if !recognized || result.Kind != harness.StreamEventResult || result.Succeeded {
		t.Fatalf("failed result = %+v", result)
	}
	if _, recognized := adapter.ParseStreamEvent(map[string]any{"type": "unknown.frame"}); recognized {
		t.Fatal("unknown frame recognized")
	}
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
