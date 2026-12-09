package providers

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	claudeFileTools = setOf("Read", "Write", "Edit", "MultiEdit", "NotebookRead", "NotebookEdit",
		"Glob", "Grep", "LS", "View", "Create", "StrReplace", "ApplyPatch")
	claudeShellTools = setOf("Bash", "BashOutput", "KillShell")
)

type Claude struct{}

func (Claude) Kind() string { return "claude" }

func (Claude) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "claude", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok {
			return discovered{}
		}
		// The logged session id owns the file. A sidechain file (agent-*.jsonl)
		// still logs the owning session, so the filename is never the identity.
		id := firstNonEmpty(
			fieldString(object, "sessionId"),
			fieldString(object, "session_id"),
			fallbackSessionID(path),
		)
		if id == "" {
			return discovered{}
		}
		return discovered{
			NativeID:       id,
			CWD:            fieldString(object, "cwd"),
			GitBranch:      fieldString(object, "gitBranch"),
			HarnessVersion: fieldString(object, "version"),
			OK:             true,
		}
	})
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
	session := newCollectedSession("claude", ref)
	saved := claudeContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	drafts := make([]collector.TurnDraft, 0, len(records))
	var lastTime = session.StartedAt

	for _, record := range records {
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
		if session.StartedAt.IsZero() {
			session.StartedAt = occurredAt
		}
		imported := fieldString(object, "sessionId") != "" &&
			fieldString(object, "sessionId") != ref.NativeSessionID
		entryID := fieldString(object, "uuid")
		parentID := fieldString(object, "parentUuid")

		if fieldBool(object, "isCompactSummary") || fieldString(object, "subtype") == "compact_boundary" ||
			fieldString(object, "type") == "summary" {
			content := fieldString(object, "summary")
			if content == "" {
				content = contentText(fieldRaw(nested(object, "message"), "content"))
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           collector.RoleCompaction,
				Content:        content,
				IsImportedSeed: imported,
				OccurredAt:     occurredAt,
			})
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
					NativeEntryID:  entryID,
					ParentEntryID:  parentID,
					Role:           resolvedRole,
					Model:          model,
					Content:        plain,
					IsImportedSeed: imported,
					OccurredAt:     occurredAt,
				})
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
				paths := toolPaths(structured)
				callID := fieldString(block, "id")
				if callID == "" {
					callID = entryID + ":tool:" + itoa(index)
				}
				tools.put(callID, toolMeta{Name: name, Paths: paths})
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     entryID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					ToolClass:         claudeToolClass(name, structured),
					StructuredPayload: structured,
					FilesTouched:      paths,
					ToolTargets:       paths,
					IsImportedSeed:    imported,
					OccurredAt:        occurredAt,
				})
			case "tool_result":
				if role != "user" {
					continue
				}
				callID := fieldString(block, "tool_use_id")
				info := tools.get(callID)
				var payload json.RawMessage
				if fieldBool(block, "is_error") {
					payload = json.RawMessage(`{"is_error":true}`)
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     resultEntryID(entryID, callID),
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          info.Name,
					ToolClass:         claudeToolClass(info.Name, nil),
					Content:           contentText(fieldRaw(block, "content")),
					StructuredPayload: payload,
					FilesTouched:      info.Paths,
					ToolTargets:       info.Paths,
					IsImportedSeed:    imported,
					OccurredAt:        occurredAt,
				})
			}
		}
		if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           resolvedRole,
				Model:          model,
				Content:        text,
				IsImportedSeed: imported,
				OccurredAt:     occurredAt,
			})
		}
	}
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: claudeContinuation{Tools: tools},
	}
}

func claudeToolClass(name string, structured json.RawMessage) collector.ToolClass {
	switch {
	case nameIn(name, claudeFileTools):
		return collector.ToolClassFile
	case nameIn(name, claudeShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case isMCPToolName(name):
		return collector.ToolClassMCP
	default:
		return collector.ToolClassOther
	}
}

func resultEntryID(entryID, callID string) string {
	if entryID != "" {
		return entryID
	}
	if callID == "" {
		return ""
	}
	return callID + ":result"
}
