package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type OpenCode struct{}

func (OpenCode) Kind() string { return "opencode" }

func (OpenCode) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "opencode", roots, func(path string, head []byte) discovered {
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
			OK: true,
		}
	})
}

func (OpenCode) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanSnapshot(ctx, ref.Path, cursor, openCodeRecordID)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	drafts, session := decodeOpenCode(scan.Records, ref)
	delta := collector.DeltaFromSnapshot(scan, drafts)
	delta.FallbackTime = session.StartedAt
	delta.Session = session
	return delta, nil
}

func openCodeRecordID(record collector.Record) (string, bool) {
	if record.Skipped {
		return "", false
	}
	object, ok := decodeObject(record.Line)
	if !ok {
		return "", false
	}
	id := firstNonEmpty(fieldString(object, "id"), fieldString(object, "messageID"))
	return id, id != ""
}

type openCodeTool struct {
	name  string
	paths []string
}

type openCodeResultMeta struct {
	Status   string `json:"status,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

func decodeOpenCode(records []collector.Record, ref collector.SourceRef) ([]collector.TurnDraft, *collector.CollectedSession) {
	session := &collector.CollectedSession{
		HarnessKind:      "opencode",
		NativeSessionID:  ref.NativeSessionID,
		CWD:              ref.CWD,
		Origin:           ref.Origin,
		WorktreeToplevel: ref.WorktreeToplevel,
		Seed:             ref.Seed,
	}
	tools := make(map[string]openCodeTool)
	drafts := make([]collector.TurnDraft, 0, len(records))
	for _, record := range records {
		if record.Skipped {
			continue
		}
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
		if session.StartedAt.IsZero() && !occurredAt.IsZero() {
			session.StartedAt = occurredAt
		}
		if cwd := firstNonEmpty(fieldString(object, "worktree"), fieldString(object, "cwd")); cwd != "" {
			session.CWD = cwd
		}
		rowType := fieldString(object, "type")
		data := nested(object, "data")
		if data != nil {
			drafts = appendOpenCodeData(drafts, data, rowType, entryID, parentID, tools, occurredAt)
			continue
		}
		role, valid := openCodeRole(firstNonEmpty(fieldString(object, "role"), rowType))
		if !valid {
			continue
		}
		text := contentText(fieldRaw(object, "content"))
		if text == "" {
			text = fieldString(object, "text")
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID: entryID,
			ParentEntryID: parentID,
			Role:          role,
			ToolName:      firstNonEmpty(fieldString(object, "tool_name"), fieldString(object, "tool")),
			Content:       text,
			OccurredAt:    occurredAt,
		})
	}
	return drafts, session
}

func appendOpenCodeData(
	drafts []collector.TurnDraft,
	data jsonObject,
	rowType, entryID, parentID string,
	tools map[string]openCodeTool,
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
				input := fieldRaw(state, "input")
				content, structured := normalizeArguments(input)
				paths := toolPaths(structured)
				tools[callID] = openCodeTool{name: name, paths: paths}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     entryID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					Content:           content,
					StructuredPayload: structured,
					FilesTouched:      paths,
					ToolTargets:       paths,
					OccurredAt:        occurredAt,
				})
				output := openCodeStateOutput(state)
				status := fieldString(state, "status")
				if output == "" && status != "completed" && status != "error" {
					continue
				}
				meta := openCodeResultMeta{Status: status}
				resultPayload, _ := json.Marshal(meta)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID + ":result",
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          name,
					Content:           output,
					StructuredPayload: resultPayload,
					FilesTouched:      paths,
					ToolTargets:       paths,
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
		commandPayload, _ := json.Marshal(map[string]string{"command": command})
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     callID,
			ParentEntryID:     entryID,
			Role:              collector.RoleToolCall,
			ToolName:          name,
			Content:           command,
			StructuredPayload: commandPayload,
			OccurredAt:        occurredAt,
		})
		output := openCodeOutputText(fieldRaw(data, "output"))
		if output != "" || data["exit"] != nil {
			exit := int(fieldInt(data, "exit"))
			resultPayload, _ := json.Marshal(openCodeResultMeta{ExitCode: &exit})
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID + ":result",
				ParentEntryID:     callID,
				Role:              collector.RoleToolResult,
				ToolName:          name,
				Content:           output,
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

func openCodeStateOutput(state jsonObject) string {
	if state == nil {
		return ""
	}
	if text := contentText(fieldRaw(state, "content")); text != "" {
		return text
	}
	if raw := fieldRaw(state, "structured"); len(raw) > 0 {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text
		}
		return string(raw)
	}
	return fieldString(state, "output")
}

func openCodeOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	if object, ok := decodeObject(raw); ok {
		if value := fieldString(object, "output"); value != "" {
			return value
		}
		if value := contentText(fieldRaw(object, "content")); value != "" {
			return value
		}
	}
	return string(raw)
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

func firstTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}
