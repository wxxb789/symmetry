package codex

import (
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// ParseStreamEvent decodes one `codex exec --json` NDJSON frame into the shared
// supervised-turn vocabulary. The last return value is false for frames this
// adapter does not own, so the caller falls through to generic line handling.
func (Adapter) ParseStreamEvent(raw map[string]any) (harness.StreamEvent, bool) {
	eventType, _ := raw["type"].(string)
	sessionID, _ := raw["thread_id"].(string)
	sessionID = strings.TrimSpace(sessionID)
	switch eventType {
	case "thread.started":
		// Codex proves the native session before any turn exists.
		return harness.StreamEvent{Kind: harness.StreamEventSessionStarted, SessionID: sessionID}, true
	case "turn.started":
		event := harness.StreamEvent{Kind: harness.StreamEventTurnStarted, SessionID: sessionID}
		event.SeedSHA256, event.HasSeedSHA256 = harness.SeedAttestation(raw)
		return event, true
	case "item.started", "item.completed":
		event := harness.StreamEvent{Kind: harness.StreamEventItem, SessionID: sessionID}
		event.ToolNames, event.UnknownToolEffect = itemToolEvidence(raw)
		if eventType == "item.completed" {
			event.ReplyText = itemReplyText(raw)
		}
		return event, true
	case "turn.failed", "error":
		return harness.StreamEvent{Kind: harness.StreamEventTurnFailed, SessionID: sessionID}, true
	case "turn.completed":
		_, hasUsage := raw["usage"].(map[string]any)
		return harness.StreamEvent{Kind: harness.StreamEventTurnCompleted, SessionID: sessionID, HasUsage: hasUsage}, true
	default:
		return harness.StreamEvent{}, false
	}
}

// itemReplyText extracts human-visible assistant text from a completed item.
func itemReplyText(raw map[string]any) string {
	item, ok := raw["item"].(map[string]any)
	if !ok {
		return ""
	}
	itemType, _ := item["type"].(string)
	if itemType != "agent_message" && itemType != "message" && itemType != "assistant_message" {
		return ""
	}
	if text, ok := item["text"].(string); ok && strings.TrimSpace(text) != "" {
		return text
	}
	content, ok := item["content"].([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, block := range content {
		entry, ok := block.(map[string]any)
		if !ok {
			continue
		}
		if text, ok := entry["text"].(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// itemToolEvidence extracts invoked tools from a Codex item frame and flags any
// item whose effect the daemon cannot bound (including every MCP call).
func itemToolEvidence(raw map[string]any) ([]string, bool) {
	var (
		names   []string
		unknown bool
	)
	classify := func(rawName string) {
		name := strings.TrimSpace(rawName)
		if name == "" {
			unknown = true
			return
		}
		mutating, unbounded := harness.ClassifyToolName(name)
		if mutating || unbounded {
			names = append(names, name)
		}
		if unbounded {
			unknown = true
		}
	}
	if tool, ok := raw["tool"].(string); ok && strings.TrimSpace(tool) != "" {
		classify(tool)
	}
	if name, ok := raw["name"].(string); ok && strings.TrimSpace(name) != "" {
		classify(name)
	}
	item, ok := raw["item"].(map[string]any)
	if !ok {
		return names, unknown
	}
	itemType, _ := item["type"].(string)
	switch itemType {
	case "agent_message", "message", "assistant_message", "reasoning", "todo_list", "web_search":
		// Non-tool or read-only Codex item types.
	case "command_execution", "file_change", "patch_apply":
		names = append(names, "bash")
	case "mcp_tool_call":
		// External MCP servers cannot prove zero side effects by tool name alone:
		// record every call under its `server/tool` identity as unknown-effecting.
		serverID, _ := item["server"].(string)
		serverID = strings.TrimSpace(serverID)
		toolID, _ := item["tool"].(string)
		if strings.TrimSpace(toolID) == "" {
			toolID, _ = item["name"].(string)
		}
		toolID = strings.TrimSpace(toolID)
		unknown = true
		switch {
		case serverID != "" && toolID != "":
			names = append(names, "mcp:"+serverID+"/"+toolID)
		case toolID != "":
			names = append(names, "mcp:"+toolID)
		case serverID != "":
			names = append(names, "mcp:"+serverID)
		default:
			names = append(names, "mcp_tool_call")
		}
	default:
		toolID, _ := item["tool"].(string)
		if strings.TrimSpace(toolID) == "" {
			toolID, _ = item["name"].(string)
		}
		if strings.TrimSpace(toolID) != "" {
			classify(toolID)
		} else if strings.TrimSpace(itemType) != "" {
			names = append(names, strings.TrimSpace(itemType))
			unknown = true
		}
	}
	return names, unknown
}
