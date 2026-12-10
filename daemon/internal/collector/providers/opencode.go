package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	openCodeFileTools  = setOf("read", "write", "edit", "patch", "list", "glob", "grep", "view")
	openCodeWriteTools = setOf("write", "edit", "patch")
	openCodeShellTools = setOf("bash", "shell", "exec", "run", "terminal")
)

type OpenCode struct{}

func (OpenCode) Kind() string { return "opencode" }

func (OpenCode) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	jsonlRefs, jsonlErr := walkSources(ctx, "opencode", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok {
			return discovered{}
		}
		if object["createdAt"] != nil || fieldString(object, "type") == "session" ||
			fieldString(object, "sessionId") != "" {
			return discovered{}
		}
		opencodeShape := object["time_created"] != nil || object["sessionID"] != nil ||
			object["session_id"] != nil || (object["id"] != nil && object["data"] != nil)
		genericShape := object["role"] != nil && object["content"] != nil && pathLooksLikeOpencode(path)
		if !opencodeShape && !genericShape {
			return discovered{}
		}
		id := firstNonEmpty(
			fieldString(object, "sessionID"),
			fieldString(object, "session_id"),
			fallbackSessionID(path),
		)
		return discovered{
			NativeID: id,
			CWD: firstNonEmpty(
				fieldString(object, "worktree"),
				fieldString(object, "cwd"),
				fieldString(object, "directory"),
			),
			OK: id != "",
		}
	})
	sqliteRefs, sqliteErr := discoverOpenCodeSQLite(ctx, roots)
	refs := make([]collector.SourceRef, 0, len(jsonlRefs)+len(sqliteRefs))
	refs = append(refs, jsonlRefs...)
	refs = append(refs, sqliteRefs...)
	sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
	return refs, errors.Join(jsonlErr, sqliteErr)
}

func (OpenCode) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	if isOpenCodeSQLitePath(ref.Path) {
		return parseOpenCodeSQLite(ctx, ref, cursor)
	}
	scan, err := collector.ScanSnapshotVerified(ctx, ref, cursor, openCodeRecordID)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	if scan.Incomplete {
		return collector.DeltaFromSnapshot(scan, nil), nil
	}
	drafts, session := decodeOpenCode(scan.Records, ref, cursor)
	delta := collector.DeltaFromSnapshot(scan, drafts)
	if session != nil {
		delta.FallbackTime = session.StartedAt
		delta.Session = session
	}
	return delta, nil
}

func openCodeRecordID(record collector.Record) (string, string, bool) {
	object, ok := decodeObject(record.Line)
	if !ok {
		return "", "", false
	}
	id := firstNonEmpty(fieldString(object, "id"), fieldString(object, "messageID"))
	if id == "" {
		return "", "", false
	}
	version := ""
	for _, key := range []string{"updated_at", "time_updated", "updated"} {
		if millis := fieldInt(object, key); millis > 0 {
			version = fmt.Sprintf("%013d", millis)
			break
		}
	}
	return id, version, true
}

type openCodeResultMeta struct {
	Status     string          `json:"status,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	Structured json.RawMessage `json:"structured,omitempty"`
}

func decodeOpenCode(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) ([]collector.TurnDraft, *collector.CollectedSession) {
	session := newCollectedSession("opencode", ref)
	hasBaselineStart := cursor.Session != nil && !cursor.Session.StartedAt.IsZero()
	if hasBaselineStart {
		session.StartedAt = cursor.Session.StartedAt
	}
	drafts := make([]collector.TurnDraft, 0, len(records))
	for _, record := range records {
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
		}
		entryID := firstNonEmpty(fieldString(object, "id"), fieldString(object, "messageID"))
		parentID := firstNonEmpty(fieldString(object, "parentID"), fieldString(object, "parent_id"))
		occurredAt := firstTime(
			timestampFromAny(fieldRaw(object, "time_created")),
			timestampFromAny(fieldRaw(object, "created")),
			timestampFromAny(fieldRaw(object, "updated_at")),
			timestampFromAny(fieldRaw(object, "timestamp")),
		)
		if !hasBaselineStart && !occurredAt.IsZero() {
			if session.StartedAt.IsZero() || occurredAt.Before(session.StartedAt) {
				session.StartedAt = occurredAt
			}
		}
		rowType := fieldString(object, "type")
		data := nested(object, "data")
		if data != nil {
			before := len(drafts)
			drafts = appendOpenCodeData(drafts, data, rowType, entryID, parentID, occurredAt)
			for i := before; i < len(drafts); i++ {
				drafts[i].SourceOffsetEnd = record.EndOffset
				drafts[i].SnapshotRowKey = record.RowKey
				drafts[i].SnapshotRowDigest = record.RowDigest
			}
			continue
		}
		role, valid := openCodeRole(firstNonEmpty(fieldString(object, "role"), rowType))
		if !valid {
			continue
		}
		text, structuredOut := decodeStructuredOrText(fieldRaw(object, "content"))
		if text == "" && len(structuredOut) == 0 {
			text = fieldString(object, "text")
		}
		toolName := firstNonEmpty(fieldString(object, "tool_name"), fieldString(object, "tool"))
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     entryID,
			ParentEntryID:     parentID,
			Role:              role,
			ToolName:          toolName,
			ToolClass:         openCodeToolClass(toolName, object, nil),
			Content:           text,
			StructuredPayload: structuredOut,
			OccurredAt:        occurredAt,
			SourceOffsetEnd:   record.EndOffset,
			SnapshotRowKey:    record.RowKey,
			SnapshotRowDigest: record.RowDigest,
		})
	}
	return drafts, session
}

func appendOpenCodeData(
	drafts []collector.TurnDraft,
	data jsonObject,
	rowType, entryID, parentID string,
	occurredAt time.Time,
) []collector.TurnDraft {
	role := firstNonEmpty(fieldString(data, "role"), rowType)
	model := firstNonEmpty(fieldString(nested(data, "model"), "id"), fieldString(data, "modelID"))
	switch role {
	case "user":
		text := firstNonEmpty(fieldString(data, "text"), contentText(fieldRaw(data, "content")))
		if strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          collector.RoleUser,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	case "assistant":
		blocks, ok := blocksOf(fieldRaw(data, "content"))
		if !ok {
			text := firstNonEmpty(fieldString(data, "text"), contentText(fieldRaw(data, "content")))
			if strings.TrimSpace(text) != "" {
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID: entryID,
					ParentEntryID: parentID,
					Role:          collector.RoleAssistant,
					Model:         model,
					Content:       text,
					OccurredAt:    occurredAt,
				})
			}
			return drafts
		}
		var textParts []string
		for index, block := range blocks {
			switch fieldString(block, "type") {
			case "text":
				if value := fieldString(block, "text"); value != "" {
					textParts = append(textParts, value)
				}
			case "tool":
				callID := firstNonEmpty(fieldString(block, "id"), entryID+":tool:"+itoa(index))
				name := fieldString(block, "name")
				state := nested(block, "state")
				structured := normalizeArguments(fieldRaw(state, "input"))
				class := openCodeToolClass(name, block, structured)
				allowMissing := class == collector.ToolClassFile && nameIn(name, openCodeWriteTools)
				extracted := extractToolTargets(name, structured, allowMissing)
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
					OccurredAt:        occurredAt,
				})
				outputText, structuredResult := openCodeStateOutput(state)
				status := fieldString(state, "status")
				if outputText == "" && len(structuredResult) == 0 && status != "completed" && status != "error" {
					continue
				}
				meta := openCodeResultMeta{Status: status, Structured: structuredResult}
				resultPayload, _ := json.Marshal(meta)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID + ":result",
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          name,
					ToolClass:         class,
					Content:           outputText,
					StructuredPayload: resultPayload,
					FilesTouched:      targetPaths(extracted.Targets),
					ToolTargets:       extracted.Targets,
					TargetOverflow:    extracted.Overflow,
					OccurredAt:        occurredAt,
				})
			}
		}
		if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          collector.RoleAssistant,
				Model:         model,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	case "compaction":
		content := fieldString(data, "summary")
		if strings.TrimSpace(content) == "" {
			return drafts
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID: entryID,
			ParentEntryID: parentID,
			Role:          collector.RoleCompaction,
			Content:       content,
			OccurredAt:    occurredAt,
		})
	case "shell":
		command := fieldString(data, "command")
		callID := firstNonEmpty(fieldString(data, "callID"), entryID+":call")
		name := "bash"
		if fieldString(data, "shellID") != "" {
			name = "shell"
			callID = fieldString(data, "shellID")
		}
		// Keep shell command purely in StructuredPayload so ScrubPayload scrubs
		// structured fields and assembly derives ContentText from the scrubbed
		// value (no separate raw Content projection).
		commandPayload, _ := json.Marshal(map[string]string{"command": command})
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     callID,
			ParentEntryID:     entryID,
			Role:              collector.RoleToolCall,
			ToolName:          name,
			ToolClass:         collector.ToolClassShell,
			StructuredPayload: commandPayload,
			OccurredAt:        occurredAt,
		})
		outputText, structuredOut := openCodeOutput(fieldRaw(data, "output"))
		if outputText != "" || len(structuredOut) > 0 || data["exit"] != nil {
			var exitPtr *int
			if data["exit"] != nil {
				exit := int(fieldInt(data, "exit"))
				exitPtr = &exit
			}
			resultPayload, _ := json.Marshal(openCodeResultMeta{ExitCode: exitPtr, Structured: structuredOut})
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID + ":result",
				ParentEntryID:     callID,
				Role:              collector.RoleToolResult,
				ToolName:          name,
				ToolClass:         collector.ToolClassShell,
				Content:           outputText,
				StructuredPayload: resultPayload,
				OccurredAt:        occurredAt,
			})
		}
	case "system", "synthetic", "skill":
	default:
		text := firstNonEmpty(fieldString(data, "text"), contentText(fieldRaw(data, "content")))
		if role, valid := openCodeRole(role); valid && strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          role,
				Model:         model,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	}
	return drafts
}

// openCodeStateOutput distinguishes prose output from structured JSON results
// so structured results flow through ScrubPayload rather than raw prose.
func openCodeStateOutput(state jsonObject) (string, json.RawMessage) {
	if state == nil {
		return "", nil
	}
	if text := contentText(fieldRaw(state, "content")); text != "" {
		return text, nil
	}
	if raw := fieldRaw(state, "structured"); len(raw) > 0 && string(raw) != "null" {
		return decodeStructuredOrText(raw)
	}
	return decodeStructuredOrText(fieldRaw(state, "output"))
}

func openCodeOutput(raw json.RawMessage) (string, json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	if object, ok := decodeObject(raw); ok {
		if value := fieldString(object, "output"); value != "" {
			return value, nil
		}
		if value := contentText(fieldRaw(object, "content")); value != "" {
			return value, nil
		}
	}
	return decodeStructuredOrText(raw)
}

func openCodeRole(role string) (collector.Role, bool) {
	switch strings.ToLower(role) {
	case "user":
		return collector.RoleUser, true
	case "assistant":
		return collector.RoleAssistant, true
	case "tool", "tool_result", "toolresult":
		return collector.RoleToolResult, true
	case "compaction":
		return collector.RoleCompaction, true
	default:
		return "", false
	}
}

func openCodeToolClass(name string, block jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case hasMCPMetadata(block), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, openCodeShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case nameIn(name, openCodeFileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func firstTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}
