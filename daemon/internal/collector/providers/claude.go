package providers

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	claudeFileTools = setOf("Read", "Write", "Edit", "MultiEdit", "NotebookRead", "NotebookEdit",
		"Glob", "Grep", "LS", "View", "Create", "StrReplace", "ApplyPatch")
	claudeWriteTools = setOf("Write", "Edit", "MultiEdit", "NotebookEdit", "Create", "StrReplace", "ApplyPatch")
	claudeShellTools = setOf("Bash", "BashOutput", "KillShell")
)

type Claude struct{}

func (Claude) Kind() string { return "claude_code" }

func (Claude) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "claude_code", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok {
			return discovered{}
		}
		// Every provider receives the same discovery roots, and camelCase
		// `sessionId` is the one header discriminator only Claude Code writes
		// (OpenCode explicitly rejects it), so a bare filename never qualifies.
		sessionID := fieldString(object, "sessionId")
		isSidechain := fieldBool(object, "isSidechain") ||
			fieldString(object, "agentId") != "" ||
			fieldString(object, "agent_id") != "" ||
			strings.HasPrefix(strings.ToLower(fallbackSessionID(path)), "agent-")
		if sessionID == "" && !isSidechain {
			return discovered{}
		}
		ownerID := firstNonEmpty(
			sessionID,
			fallbackSessionID(path),
		)
		if ownerID == "" {
			return discovered{}
		}
		nativeID := claudeSessionIdentity(path, object, ownerID)
		return discovered{
			NativeID:       nativeID,
			OwnerSessionID: ownerID,
			CWD:            fieldString(object, "cwd"),
			GitBranch:      fieldString(object, "gitBranch"),
			HarnessVersion: fieldString(object, "version"),
			OK:             true,
		}
	})
}

// claudeSessionIdentity separates sidechain files (`agent-*.jsonl` or
// `isSidechain: true` / `agentId`) from their owning session so main and
// sidechain transcripts never collide on (harness, native_session_id, turn_seq)
// while preserving OwnerSessionID linkage.
func claudeSessionIdentity(path string, object jsonObject, ownerID string) string {
	agentID := fieldString(object, "agentId")
	if agentID == "" {
		agentID = fieldString(object, "agent_id")
	}
	base := fallbackSessionID(path)
	isSidechain := fieldBool(object, "isSidechain") || agentID != "" || strings.HasPrefix(strings.ToLower(base), "agent-")
	if !isSidechain {
		return ownerID
	}
	disc := agentID
	if disc == "" {
		disc = base
	}
	if disc == "" || disc == ownerID {
		disc = filepath.Base(path)
	}
	return ownerID + "#sidechain:" + disc
}

func (Claude) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	return parseJSONLSource(ctx, ref, cursor, decodeClaude)
}

type claudeContinuation struct {
	Tools *toolLedger `json:"tools,omitempty"`
}

func decodeClaude(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput {
	session := newCollectedSession("claude_code", ref)
	saved := claudeContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	drafts := make([]collector.TurnDraft, 0, len(records))
	ownerSession := firstNonEmpty(ref.OwnerSessionID, ref.NativeSessionID)
	var lastTime = session.StartedAt
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		lastTime = cursor.Session.StartedAt
	}

	for _, record := range records {
		beforeDrafts := len(drafts)
		object, ok := decodeObject(record.Line)
		if !ok || fieldBool(object, "isMeta") {
			continue
		}
		if branch := fieldString(object, "gitBranch"); branch != "" {
			session.GitBranch = branch
		}
		if version := fieldString(object, "version"); version != "" {
			session.HarnessVersion = version
		}
		occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
		if occurredAt.IsZero() {
			occurredAt = lastTime
		} else {
			lastTime = occurredAt
		}
		if session.StartedAt.IsZero() && cursor.Session == nil && !occurredAt.IsZero() {
			session.StartedAt = occurredAt
		}
		loggedSession := fieldString(object, "sessionId")
		imported := loggedSession != "" && loggedSession != ownerSession && loggedSession != ref.NativeSessionID
		entryID := fieldString(object, "uuid")
		parentID := fieldString(object, "parentUuid")

		if fieldBool(object, "isCompactSummary") || fieldString(object, "subtype") == "compact_boundary" ||
			fieldString(object, "type") == "summary" {
			content := fieldString(object, "summary")
			if content == "" {
				content = contentText(fieldRaw(nested(object, "message"), "content"))
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   entryID,
				ParentEntryID:   parentID,
				Role:            collector.RoleCompaction,
				Content:         content,
				NativeSeedHint:  imported,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
			stampRecordCheckpoint(drafts, beforeDrafts, record, claudeContinuation{Tools: tools})
			continue
		}

		message := nested(object, "message")
		if message == nil {
			continue
		}
		role := fieldString(message, "role")
		if role == "" {
			role = fieldString(object, "type")
		}
		resolvedRole, ok := roleOf(role)
		if !ok {
			continue
		}
		model := fieldString(message, "model")
		contentRaw := fieldRaw(message, "content")
		var plain string
		if json.Unmarshal(contentRaw, &plain) == nil {
			if strings.TrimSpace(plain) != "" {
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:   entryID,
					ParentEntryID:   parentID,
					Role:            resolvedRole,
					Model:           model,
					Content:         plain,
					NativeSeedHint:  imported,
					OccurredAt:      occurredAt,
					SourceOffsetEnd: record.EndOffset,
				})
				stampRecordCheckpoint(drafts, beforeDrafts, record, claudeContinuation{Tools: tools})
			}
			continue
		}
		blocks, ok := blocksOf(contentRaw)
		if !ok {
			continue
		}
		var textParts []string
		for index, block := range blocks {
			switch fieldString(block, "type") {
			case "text":
				if value := fieldString(block, "text"); value != "" {
					textParts = append(textParts, value)
				}
			case "tool_use":
				if role != "assistant" {
					continue
				}
				name := fieldString(block, "name")
				input := fieldRaw(block, "input")
				structured := normalizeArguments(input)
				callID := fieldString(block, "id")
				if callID == "" {
					callID = entryID + ":tool:" + itoa(index)
				}
				class := claudeToolClass(name, block, structured)
				allowMissing := class == collector.ToolClassFile && nameIn(name, claudeWriteTools)
				extracted := extractToolTargets(name, structured, allowMissing)
				tools.record(callID, record, toolCallInfo{
					Name:     name,
					Class:    class,
					Targets:  extracted.Targets,
					Overflow: extracted.Overflow,
				})
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     entryID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					ToolClass:         class,
					StructuredPayload: structured,
					FilesTouched:      targetPaths(extracted.Targets),
					ToolTargets:       extracted.Targets,
					TargetOverflow:    extracted.Overflow,
					NativeSeedHint:    imported,
					OccurredAt:        occurredAt,
					SourceOffsetEnd:   record.EndOffset,
				})
			case "tool_result":
				if role != "user" {
					continue
				}
				callID := fieldString(block, "tool_use_id")
				info, resolved := tools.resolve(callID, true, ref.Path, cursor.FileID, reconstructClaudeCall)
				class := collector.ToolClassOther
				if resolved {
					class = info.Class
				}
				var payload json.RawMessage
				if fieldBool(block, "is_error") {
					payload = json.RawMessage(`{"is_error":true}`)
				}
				content, structuredOut := decodeStructuredOrText(fieldRaw(block, "content"))
				if len(structuredOut) > 0 && len(payload) == 0 {
					payload = structuredOut
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     claudeResultEntryID(entryID, callID, index),
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          info.Name,
					ToolClass:         class,
					Content:           content,
					StructuredPayload: payload,
					FilesTouched:      targetPaths(info.Targets),
					ToolTargets:       info.Targets,
					TargetOverflow:    info.Overflow,
					NativeSeedHint:    imported,
					OccurredAt:        occurredAt,
					SourceOffsetEnd:   record.EndOffset,
				})
			}
		}
		if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   entryID,
				ParentEntryID:   parentID,
				Role:            resolvedRole,
				Model:           model,
				Content:         text,
				NativeSeedHint:  imported,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		}
		stampRecordCheckpoint(drafts, beforeDrafts, record, claudeContinuation{Tools: tools})
	}
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: claudeContinuation{Tools: tools},
		Unsupported:  tools.lostCount(),
	}
}

func reconstructClaudeCall(line []byte, callID string) (toolCallInfo, bool) {
	object, ok := decodeObject(line)
	if !ok {
		return toolCallInfo{}, false
	}
	entryID := fieldString(object, "uuid")
	blocks, ok := blocksOf(fieldRaw(nested(object, "message"), "content"))
	if !ok {
		return toolCallInfo{}, false
	}
	for index, block := range blocks {
		if fieldString(block, "type") != "tool_use" {
			continue
		}
		id := fieldString(block, "id")
		if id == "" {
			id = entryID + ":tool:" + itoa(index)
		}
		if id != callID {
			continue
		}
		name := fieldString(block, "name")
		structured := normalizeArguments(fieldRaw(block, "input"))
		class := claudeToolClass(name, block, structured)
		allowMissing := class == collector.ToolClassFile && nameIn(name, claudeWriteTools)
		extracted := extractToolTargets(name, structured, allowMissing)
		return toolCallInfo{
			Name:     name,
			Class:    class,
			Targets:  extracted.Targets,
			Overflow: extracted.Overflow,
		}, true
	}
	return toolCallInfo{}, false
}

// claudeToolClass checks shell/MCP evidence BEFORE the built-in file allowlist
// so an external MCP tool or command-carrying invocation cannot masquerade as
// a built-in file tool via a bare name.
func claudeToolClass(name string, block jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case hasMCPMetadata(block), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, claudeShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case nameIn(name, claudeFileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func claudeResultEntryID(entryID, callID string, index int) string {
	if entryID != "" && callID != "" {
		return entryID + ":" + callID
	}
	if entryID != "" {
		return entryID + ":result:" + itoa(index)
	}
	if callID != "" {
		return callID + ":result"
	}
	return ""
}
