package main

import (
	"encoding/json"
	"strings"
)

var knownReadOnlyTools = map[string]bool{
	"read": true, "read_file": true, "glob": true, "grep": true, "find": true,
	"ls": true, "list_dir": true, "search": true, "web_search": true, "web_fetch": true,
	"lsp": true, "ast_grep": true, "recall": true, "reflect": true, "todo": true,
}

// tryHandleProviderStreamEvent parses native JSON event streams from the SELECTED trusted
// Goal 0012 provider CLI (`codex` vs `claude`) directly in the daemon's own parser,
// requiring provider-matching framing + correlated turn/session identity, classifying
// mutating and unknown tools daemon-side, and preserving agent-message reply content
// through the streaming scrubber so native JSON replies are NEVER silently dropped before
// `NO_REPLY` evaluation (P1-03, P1-11).
func (b *supervisedTurnBridge) tryHandleProviderStreamEvent(trimmed []byte) bool {
	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return false
	}
	evType, _ := raw["type"].(string)
	if evType == "" {
		return false
	}
	// Reject provider frames carrying a conflicting run_id / turn_id correlation field.
	if r, ok := raw["run_id"].(string); ok && strings.TrimSpace(r) != "" && strings.TrimSpace(r) != b.runID {
		return true
	}
	if t, ok := raw["turn_id"].(string); ok && strings.TrimSpace(t) != "" && strings.TrimSpace(t) != b.turnID {
		return true
	}
	adapter := strings.ToLower(strings.TrimSpace(b.expectedAdapter))
	isCodex := adapter == "codex"
	isClaude := adapter == "claude" || adapter == "claude-code" || adapter == "claude_code"

	switch evType {
	case "thread.started":
		if !isCodex {
			return false
		}
		tid, _ := raw["thread_id"].(string)
		tid = strings.TrimSpace(tid)
		b.mu.Lock()
		// P1-11 & P1-R10-01: Require a strictly validated provider thread_id before
		// binding the native session and setting adapterIdentified!
		if b.trustedProvider && b.knownAdapter && isValidObservedNativeSessionID(tid) && b.observedSessionID == "" {
			b.observedSessionID = tid
			b.adapterIdentified = true
		}
		b.mu.Unlock()
		return true

	case "turn.started":
		if !isCodex {
			return false
		}
		b.mu.Lock()
		// P1-03 & P1-11: Real `codex-cli 0.175.0` emits `{"type":"turn.started"}` with NO
		// `seed_sha256` field. Require `thread.started` (valid observedSessionID + adapterIdentified)
		// BEFORE opening the native turn window. When the daemon itself delivered the verified
		// canonical seed bytes directly to the resolved trusted provider binary (`nativeSeedBound`),
		// observing `thread.started` + `turn.started` proves real native turn start.
		if b.trustedProvider && b.knownAdapter && b.adapterIdentified && b.observedSessionID != "" {
			tid, _ := raw["thread_id"].(string)
			tid = strings.TrimSpace(tid)
			if tid != "" && tid != b.observedSessionID {
				b.mu.Unlock()
				return true
			}
			if sha, ok := raw["seed_sha256"].(string); ok && strings.TrimSpace(sha) != "" {
				if b.seedSHA256 == "" || !strings.EqualFold(strings.TrimSpace(sha), b.seedSHA256) {
					b.mu.Unlock()
					return true
				}
			}
			b.streamStarted = true
			if b.nativeSeedBound && b.seedSHA256 != "" {
				b.markSeedConsumedLocked()
			}
		}
		b.mu.Unlock()
		return true

	case "system":
		if !isClaude {
			return false
		}
		// P1-11: Claude Code 2.1.340 `system/init` MUST have `subtype == "init"` AND
		// a non-empty valid `session_id`! Reject bare `system` frames with no subtype.
		sub, _ := raw["subtype"].(string)
		if strings.TrimSpace(sub) != "init" {
			return true
		}
		sid, _ := raw["session_id"].(string)
		sid = strings.TrimSpace(sid)
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && isValidObservedNativeSessionID(sid) && b.observedSessionID == "" {
			if sha, ok := raw["seed_sha256"].(string); ok && strings.TrimSpace(sha) != "" &&
				(b.seedSHA256 == "" || !strings.EqualFold(strings.TrimSpace(sha), b.seedSHA256)) {
				b.mu.Unlock()
				return true
			}
			b.streamStarted = true
			b.adapterIdentified = true
			b.observedSessionID = sid
			if b.nativeSeedBound && b.seedSHA256 != "" {
				b.markSeedConsumedLocked()
			}
		}
		b.mu.Unlock()
		return true

	case "item.started", "item.completed":
		if !isCodex {
			return false
		}
		var replyText string
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && b.streamStarted && !b.streamCompleted && !b.streamFailed {
			tid, _ := raw["thread_id"].(string)
			if tid = strings.TrimSpace(tid); tid != "" && tid != b.observedSessionID {
				b.mu.Unlock()
				return true
			}
			tools, unknownEffect := extractProviderToolEvidence(raw)
			if unknownEffect {
				b.unknownToolEffect = true
			}
			b.recordMutatingToolsLocked(tools)
			if evType == "item.completed" {
				replyText = extractProviderAgentMessage(raw)
			}
		}
		b.mu.Unlock()
		if replyText != "" {
			_, _ = b.scrubWriter.Write([]byte(replyText + "\n"))
		}
		return true

	case "assistant":
		if !isClaude {
			return false
		}
		// P1-11: Claude `assistant` frames MUST carry a non-empty matching `session_id`!
		// An in-window tool-bearing `assistant` frame with missing/empty `session_id`
		// is uncorrelatable and MUST invalidate completeness (NEVER silently dropped as clean!).
		// Well-formed frames carrying an explicitly different non-empty `session_id` may still be ignored.
		sid, _ := raw["session_id"].(string)
		sid = strings.TrimSpace(sid)
		replyText := extractProviderAgentMessage(raw)
		emitText := false
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && b.streamStarted && !b.streamCompleted && !b.streamFailed {
			if sid == "" {
				tools, unknownEffect := extractProviderToolEvidence(raw)
				if len(tools) > 0 || unknownEffect || hasClaudeToolUseBlock(raw) {
					b.unknownToolEffect = true
					b.streamFailed = true
					b.streamCompleted = false
				}
				b.mu.Unlock()
				return true
			}
			if sid != b.observedSessionID {
				b.mu.Unlock()
				return true
			}
			tools, unknownEffect := extractProviderToolEvidence(raw)
			if unknownEffect {
				b.unknownToolEffect = true
			}
			b.recordMutatingToolsLocked(tools)
			if strings.TrimSpace(replyText) != "" {
				b.claudeAssistantOut = true
				emitText = true
			}
		}
		b.mu.Unlock()
		if emitText {
			_, _ = b.scrubWriter.Write([]byte(replyText + "\n"))
		}
		return true

	case "turn.failed", "error":
		if !isCodex {
			return false
		}
		tid, _ := raw["thread_id"].(string)
		tid = strings.TrimSpace(tid)
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && b.streamStarted && (tid == "" || tid == b.observedSessionID) {
			b.streamFailed = true
			b.streamCompleted = false
		}
		b.mu.Unlock()
		return true

	case "turn.completed":
		if !isCodex {
			return false
		}
		// P1-11: Real `codex-cli 0.175.0` `turn.completed` MUST include a valid non-nil `usage`
		// object (`exec_events.rs`: `TurnCompletedEvent { usage: Usage }`). Reject bare
		// `{"type":"turn.completed"}` without `usage`!
		usageObj, ok := raw["usage"].(map[string]any)
		if !ok || usageObj == nil {
			return true
		}
		tid, _ := raw["thread_id"].(string)
		tid = strings.TrimSpace(tid)
		b.mu.Lock()
		if b.trustedProvider && b.knownAdapter && b.streamStarted && b.adapterIdentified && !b.streamFailed &&
			b.observedSessionID != "" && (tid == "" || tid == b.observedSessionID) {
			b.streamCompleted = true
		}
		b.mu.Unlock()
		return true

	case "result":
		if !isClaude {
			return false
		}
		sid, _ := raw["session_id"].(string)
		sid = strings.TrimSpace(sid)
		sub, _ := raw["subtype"].(string)
		sub = strings.TrimSpace(sub)
		isErr, _ := raw["is_error"].(bool)
		replyText, _ := raw["result"].(string)
		emitResultText := false
		b.mu.Lock()
		// P1-11: Claude `result` MUST carry exact matching `session_id`, `is_error != true`,
		// AND `subtype == "success"` before marking `streamCompleted = true`!
		// If `is_error == true` or `subtype != "success"`, mark the stream failed/unobserved
		// (NEVER `observed` with an empty tool list!).
		if b.trustedProvider && b.knownAdapter && b.streamStarted && b.adapterIdentified &&
			b.observedSessionID != "" && sid != "" && sid == b.observedSessionID {
			if isErr || sub != "success" {
				b.streamFailed = true
				b.streamCompleted = false
			} else if !b.streamFailed {
				b.streamCompleted = true
				if !b.claudeAssistantOut && strings.TrimSpace(replyText) != "" {
					emitResultText = true
				}
			}
		}
		b.mu.Unlock()
		if emitResultText {
			_, _ = b.scrubWriter.Write([]byte(replyText + "\n"))
		}
		return true

	default:
		return false
	}
}

// extractProviderAgentMessage extracts human-visible assistant reply text from
// Codex `item.completed` (`item.type == "agent_message"`) and Claude `assistant` frames
// so native JSON replies are preserved for `NO_REPLY` evaluation (P1-11).
func extractProviderAgentMessage(raw map[string]any) string {
	if item, ok := raw["item"].(map[string]any); ok {
		itType, _ := item["type"].(string)
		if itType == "agent_message" || itType == "message" || itType == "assistant_message" {
			if txt, ok := item["text"].(string); ok && strings.TrimSpace(txt) != "" {
				return txt
			}
			if content, ok := item["content"].([]any); ok {
				var parts []string
				for _, c := range content {
					if m, ok := c.(map[string]any); ok {
						if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
							parts = append(parts, txt)
						}
					}
				}
				return strings.Join(parts, "\n")
			}
		}
	}
	if msg, ok := raw["message"].(map[string]any); ok {
		if content, ok := msg["content"].([]any); ok {
			var parts []string
			for _, c := range content {
				if m, ok := c.(map[string]any); ok {
					if t, _ := m["type"].(string); t == "text" {
						if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
							parts = append(parts, txt)
						}
					}
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

// extractProviderToolEvidence extracts invoked tool names and flags any unrecognized
// or unknown-effect tool item (including Codex `mcp_tool_call` with `item.tool`) so
// unknown tool effects are NEVER treated as zero-effect evidence (P1-11).
func extractProviderToolEvidence(raw map[string]any) ([]string, bool) {
	var out []string
	unknownEffect := false
	classifyName := func(rawName string) {
		name := strings.TrimSpace(rawName)
		if name == "" {
			unknownEffect = true
			return
		}
		lower := strings.ToLower(name)
		if knownMutatingTools[lower] {
			out = append(out, name)
		} else if !knownReadOnlyTools[lower] {
			// Unrecognized / arbitrary tool (e.g. MCP tool) is NOT proven zero-effect!
			out = append(out, name)
			unknownEffect = true
		}
	}

	if t, ok := raw["tool"].(string); ok && strings.TrimSpace(t) != "" {
		classifyName(t)
	}
	if name, ok := raw["name"].(string); ok && strings.TrimSpace(name) != "" {
		classifyName(name)
	}
	if item, ok := raw["item"].(map[string]any); ok {
		itType, _ := item["type"].(string)
		switch itType {
		case "agent_message", "message", "assistant_message", "reasoning", "todo_list", "web_search":
			// Non-tool / read-only Codex item types.
		case "command_execution", "file_change", "patch_apply":
			out = append(out, "bash")
		case "mcp_tool_call":
			// P1-11: External MCP servers CANNOT prove zero side effects by unqualified tool name!
			// Record EVERY `mcp_tool_call` with `server/tool` identity as unknown/potentially mutating.
			serverID, _ := item["server"].(string)
			serverID = strings.TrimSpace(serverID)
			toolID, _ := item["tool"].(string)
			if strings.TrimSpace(toolID) == "" {
				toolID, _ = item["name"].(string)
			}
			toolID = strings.TrimSpace(toolID)
			unknownEffect = true
			switch {
			case serverID != "" && toolID != "":
				out = append(out, "mcp:"+serverID+"/"+toolID)
			case toolID != "":
				out = append(out, "mcp:"+toolID)
			case serverID != "":
				out = append(out, "mcp:"+serverID)
			default:
				out = append(out, "mcp_tool_call")
			}
		default:
			// Any other Codex item carrying a tool/name or unknown item type is NOT zero-effect!
			toolID, _ := item["tool"].(string)
			if strings.TrimSpace(toolID) == "" {
				toolID, _ = item["name"].(string)
			}
			if strings.TrimSpace(toolID) != "" {
				classifyName(toolID)
			} else if strings.TrimSpace(itType) != "" {
				out = append(out, strings.TrimSpace(itType))
				unknownEffect = true
			}
		}
	}
	if msg, ok := raw["message"].(map[string]any); ok {
		if content, ok := msg["content"].([]any); ok {
			for _, c := range content {
				if m, ok := c.(map[string]any); ok && m["type"] == "tool_use" {
					name, _ := m["name"].(string)
					classifyName(name)
				}
			}
		}
	}
	return out, unknownEffect
}

func (b *supervisedTurnBridge) recordMutatingToolsLocked(names []string) {
	for _, toolName := range names {
		toolName = strings.TrimSpace(toolName)
		if toolName == "" {
			continue
		}
		if b.rt != nil {
			if cleaned, err := b.rt.scrubText([]byte(toolName)); err == nil {
				toolName = strings.TrimSpace(string(cleaned))
			}
		}
		if toolName != "" {
			b.mutatingTools = append(b.mutatingTools, toolName)
		}
	}
}

func hasClaudeToolUseBlock(raw map[string]any) bool {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return false
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return false
	}
	for _, c := range content {
		if m, ok := c.(map[string]any); ok {
			if t, _ := m["type"].(string); t == "tool_use" || t == "server_tool_use" || t == "mcp_tool_use" {
				return true
			}
		}
	}
	return false
}
