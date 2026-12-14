package claudecode

import (
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// ParseStreamEvent decodes one `claude --output-format stream-json` NDJSON frame
// into the shared supervised-turn vocabulary. The last return value is false for
// frames this adapter does not own, so the caller falls through to generic line
// handling.
func (Adapter) ParseStreamEvent(raw map[string]any) (harness.StreamEvent, bool) {
	eventType, _ := raw["type"].(string)
	sessionID, _ := raw["session_id"].(string)
	sessionID = strings.TrimSpace(sessionID)
	switch eventType {
	case "system":
		// Claude opens the session and the turn together on `system/init`; a bare
		// `system` frame without that subtype proves nothing and is consumed.
		subtype, _ := raw["subtype"].(string)
		if strings.TrimSpace(subtype) != "init" {
			return harness.StreamEvent{Kind: harness.StreamEventNone}, true
		}
		event := harness.StreamEvent{
			Kind:      harness.StreamEventSessionStarted,
			OpenTurn:  true,
			SessionID: sessionID,
		}
		event.SeedSHA256, event.HasSeedSHA256 = harness.SeedAttestation(raw)
		return event, true
	case "assistant":
		event := harness.StreamEvent{
			Kind:            harness.StreamEventItem,
			SessionID:       sessionID,
			SessionRequired: true,
			ReplyText:       assistantReplyText(raw),
		}
		event.ToolNames, event.UnknownToolEffect, event.ToolUse = assistantToolEvidence(raw)
		return event, true
	case "result":
		subtype, _ := raw["subtype"].(string)
		isError, _ := raw["is_error"].(bool)
		text, _ := raw["result"].(string)
		reply := ""
		if strings.TrimSpace(text) != "" {
			reply = text
		}
		return harness.StreamEvent{
			Kind:      harness.StreamEventResult,
			SessionID: sessionID,
			Succeeded: !isError && strings.TrimSpace(subtype) == "success",
			ReplyText: reply,
		}, true
	default:
		return harness.StreamEvent{}, false
	}
}

// assistantReplyText joins the text blocks of one assistant message.
func assistantReplyText(raw map[string]any) string {
	content := assistantContent(raw)
	var parts []string
	for _, block := range content {
		if block["type"] != "text" {
			continue
		}
		if text, ok := block["text"].(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// assistantToolEvidence extracts invoked tools from assistant content blocks and
// reports whether any tool-use block is present at all.
func assistantToolEvidence(raw map[string]any) ([]string, bool, bool) {
	var (
		names   []string
		unknown bool
		toolUse bool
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
	for _, block := range assistantContent(raw) {
		switch block["type"] {
		case "tool_use":
			toolUse = true
			name, _ := block["name"].(string)
			classify(name)
		case "server_tool_use", "mcp_tool_use":
			// Server-side and MCP tool blocks carry no bounded client effect.
			toolUse = true
		}
	}
	return names, unknown, toolUse
}

// assistantContent returns the message content blocks of an assistant frame.
func assistantContent(raw map[string]any) []map[string]any {
	message, ok := raw["message"].(map[string]any)
	if !ok {
		return nil
	}
	content, ok := message["content"].([]any)
	if !ok {
		return nil
	}
	blocks := make([]map[string]any, 0, len(content))
	for _, entry := range content {
		if block, ok := entry.(map[string]any); ok {
			blocks = append(blocks, block)
		}
	}
	return blocks
}
