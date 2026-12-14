package copilot

import (
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// ParseStreamEvent decodes one `copilot -p --output-format json` JSONL frame
// into the shared supervised-turn vocabulary. Frames this adapter does not own
// return false so the caller falls through to generic line handling.
//
// Copilot prompt-mode frames carry the same `{type,data,id,timestamp}` envelope
// as the persisted session event log; `result` is the only terminal frame and
// carries the session correlation plus its own exit code. `assistant.turn_end`
// closes one model-loop turn, not the whole prompt, so it never completes the
// supervised turn by itself.
func (Adapter) ParseStreamEvent(raw map[string]any) (harness.StreamEvent, bool) {
	eventType := stringField(raw, "type")
	if eventType == "" {
		return harness.StreamEvent{}, false
	}
	sessionID := stringField(raw, "sessionId")
	data, _ := raw["data"].(map[string]any)
	if sessionID == "" {
		sessionID = stringField(data, "sessionId")
	}

	switch eventType {
	case "session.start", "session.resume":
		return harness.StreamEvent{Kind: harness.StreamEventSessionStarted, SessionID: sessionID}, true
	case "assistant.turn_start":
		event := harness.StreamEvent{Kind: harness.StreamEventTurnStarted, SessionID: sessionID, OpenTurn: true}
		event.SeedSHA256, event.HasSeedSHA256 = harness.SeedAttestation(raw)
		return event, true
	case "assistant.message", "assistant.message_start":
		return assistantMessageEvent(data), true
	case "assistant.message_delta", "assistant.reasoning", "assistant.reasoning_delta",
		"assistant.turn_end", "session.idle", "session.shutdown", "assistant.usage",
		"user.message", "system.message", "session.tools_updated":
		return harness.StreamEvent{Kind: harness.StreamEventNone, SessionID: sessionID}, true
	case "tool.execution_start":
		return toolStartEvent(data), true
	case "tool.execution_complete":
		// The complete frame names the call but not the tool; the originating
		// assistant/tool-start frame already contributed the tool identity.
		return harness.StreamEvent{
			Kind: harness.StreamEventItem, SessionID: sessionID, ToolUse: true,
		}, true
	case "session.error", "error", "model.call_failure", "abort":
		return harness.StreamEvent{Kind: harness.StreamEventTurnFailed, SessionID: sessionID}, true
	case "result":
		succeeded := true
		if code, ok := numericField(raw, "exitCode"); ok {
			succeeded = code == 0
		}
		if message := stringField(data, "error"); message != "" {
			succeeded = false
		}
		return harness.StreamEvent{
			Kind: harness.StreamEventResult, SessionID: sessionID, Succeeded: succeeded,
		}, true
	default:
		return harness.StreamEvent{}, false
	}
}

// assistantMessageEvent records human-visible assistant text and every tool
// request carried by the frame. A subagent reply (`parentToolCallId` set) stays
// visible as an item but never contributes the parent's final reply text.
func assistantMessageEvent(data map[string]any) harness.StreamEvent {
	event := harness.StreamEvent{Kind: harness.StreamEventItem}
	if data == nil {
		return event
	}
	if stringField(data, "parentToolCallId") == "" {
		event.ReplyText = stringField(data, "content")
	}
	requests, _ := data["toolRequests"].([]any)
	if len(requests) == 0 {
		return event
	}
	event.ToolUse = true
	for _, raw := range requests {
		request, ok := raw.(map[string]any)
		if !ok {
			event.UnknownToolEffect = true
			continue
		}
		name := stringField(request, "name")
		mcp := stringField(request, "mcpServerName") != "" || stringField(request, "mcpToolName") != ""
		mutating, unknown := copilotToolEffect(name, mcp)
		if mutating || unknown {
			event.ToolNames = append(event.ToolNames, name)
		}
		if unknown {
			event.UnknownToolEffect = true
		}
	}
	return event
}

func toolStartEvent(data map[string]any) harness.StreamEvent {
	event := harness.StreamEvent{
		Kind: harness.StreamEventItem, ToolUse: true,
	}
	if data == nil {
		event.UnknownToolEffect = true
		return event
	}
	name := stringField(data, "toolName")
	mcp := stringField(data, "mcpServerName") != "" || stringField(data, "mcpToolName") != ""
	mutating, unknown := copilotToolEffect(name, mcp)
	if mutating || unknown {
		event.ToolNames = append(event.ToolNames, name)
	}
	event.UnknownToolEffect = unknown
	return event
}

// copilotToolEffect mirrors the CLI's own tool vocabulary. Unrecognized and MCP
// tools are never assumed read-only: external side effects cannot be bounded by
// a tool name alone.
func copilotToolEffect(name string, mcp bool) (mutating, unknown bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false, true
	}
	if mcp {
		return false, true
	}
	switch lower {
	case "bash", "powershell", "shell", "local_shell", "run_command", "terminal",
		"create", "edit", "write", "apply_patch", "patch", "delete", "rm", "mv":
		return true, false
	case "view", "read", "read_file", "glob", "grep", "find", "ls", "list", "search",
		"web_search", "web_fetch", "report_intent", "update_todo", "todo", "skill":
		return false, false
	case "task":
		// A task launches a subagent whose tools are not visible in this frame.
		return false, true
	default:
		if mutating, unknown := harness.ClassifyToolName(lower); !unknown {
			return mutating, false
		}
		return false, true
	}
}

func stringField(object map[string]any, key string) string {
	if object == nil {
		return ""
	}
	value, _ := object[key].(string)
	return value
}

func numericField(object map[string]any, key string) (float64, bool) {
	if object == nil {
		return 0, false
	}
	switch value := object[key].(type) {
	case float64:
		return value, true
	case int:
		return float64(value), true
	case int64:
		return float64(value), true
	default:
		return 0, false
	}
}
