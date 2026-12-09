package providers

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type Codex struct{}

func (Codex) Kind() string { return "codex" }

func (Codex) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "codex", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok || fieldString(object, "type") != "session_meta" {
			return discovered{}
		}
		payload := nested(object, "payload")
		id := fieldString(payload, "id")
		if id == "" {
			id = fieldString(payload, "session_id")
		}
		if id == "" {
			id = fallbackSessionID(path)
		}
		cwd := fieldString(payload, "cwd")
		return discovered{
			NativeID:  id,
			CWD:       cwd,
			GitBranch: fieldString(nested(payload, "git"), "branch"),
			OK:        true,
		}
	})
}

func (Codex) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	drafts, session := decodeCodex(scan.Records, ref)
	delta := collector.DeltaFromScan(scan, drafts)
	delta.FallbackTime = session.StartedAt
	delta.Session = session
	return delta, nil
}

type codexTool struct {
	name  string
	paths []string
}

func decodeCodex(records []collector.Record, ref collector.SourceRef) ([]collector.TurnDraft, *collector.CollectedSession) {
	session := &collector.CollectedSession{
		HarnessKind:      "codex",
		NativeSessionID:  ref.NativeSessionID,
		CWD:              ref.CWD,
		GitBranch:        ref.GitBranch,
		Origin:           ref.Origin,
		WorktreeToplevel: ref.WorktreeToplevel,
		Seed:             ref.Seed,
	}
	tools := make(map[string]codexTool)
	messageSeen := make(map[string]struct{})
	drafts := make([]collector.TurnDraft, 0, len(records))
	var (
		ownSessionID string
		foreign      bool
		model        string
		lastTime     = session.StartedAt
	)

	for _, record := range records {
		if record.Skipped {
			continue
		}
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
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
		switch fieldString(object, "type") {
		case "session_meta":
			payload := nested(object, "payload")
			id := fieldString(payload, "id")
			if id != "" {
				if ownSessionID == "" {
					ownSessionID = id
				}
				foreign = ownSessionID != id
			}
			if cwd := fieldString(payload, "cwd"); cwd != "" {
				session.CWD = cwd
			}
			if git := nested(payload, "git"); git != nil {
				if branch := fieldString(git, "branch"); branch != "" {
					session.GitBranch = branch
				}
			}
			if session.Seed == nil {
				source := fieldString(payload, "forked_from_id")
				if source == "" {
					source = fieldString(nested(payload, "history_base"), "thread_id")
				}
				if source != "" {
					session.Seed = &collector.SeedLineage{SourceSessionID: source}
				}
			}
		case "turn_context":
			if value := fieldString(nested(object, "payload"), "model"); value != "" {
				model = value
			}
		case "compacted", "compaction":
			payload := nested(object, "payload")
			content := fieldString(payload, "message")
			if content == "" {
				content = fieldString(payload, "summary")
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  fieldString(payload, "id"),
				Role:           collector.RoleCompaction,
				Content:        content,
				IsImportedSeed: foreign,
				OccurredAt:     occurredAt,
			})
		case "response_item":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			entryID := fieldString(payload, "id")
			switch fieldString(payload, "type") {
			case "message":
				role := fieldString(payload, "role")
				if role != "user" && role != "assistant" {
					continue
				}
				text := contentText(fieldRaw(payload, "content"))
				if strings.TrimSpace(text) == "" {
					continue
				}
				messageSeen[role+"\x00"+text] = struct{}{}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:  entryID,
					Role:           roleOf(role),
					Model:          model,
					Content:        text,
					IsImportedSeed: foreign,
					OccurredAt:     occurredAt,
				})
			case "agent_message":
				text := fieldString(payload, "message")
				if text != "" {
					drafts = append(drafts, collector.TurnDraft{
						NativeEntryID:  entryID,
						Role:           collector.RoleAssistant,
						Model:          model,
						Content:        text,
						IsImportedSeed: foreign,
						OccurredAt:     occurredAt,
					})
				}
			case "function_call", "custom_tool_call":
				name := fieldString(payload, "name")
				callID := fieldString(payload, "call_id")
				if callID == "" {
					callID = entryID
				}
				arguments := fieldRaw(payload, "arguments")
				if len(arguments) == 0 {
					arguments = fieldRaw(payload, "input")
				}
				content, structured := normalizeArguments(arguments)
				paths := toolPaths(structured)
				tools[callID] = codexTool{name: name, paths: paths}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					Content:           content,
					StructuredPayload: structured,
					FilesTouched:      paths,
					ToolTargets:       paths,
					IsImportedSeed:    foreign,
					OccurredAt:        occurredAt,
				})
			case "function_call_output", "custom_tool_call_output":
				callID := fieldString(payload, "call_id")
				info := tools[callID]
				output := responseOutputText(fieldRaw(payload, "output"))
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:  callID,
					ParentEntryID:  callID,
					Role:           collector.RoleToolResult,
					ToolName:       info.name,
					Content:        output,
					FilesTouched:   info.paths,
					ToolTargets:    info.paths,
					IsImportedSeed: foreign,
					OccurredAt:     occurredAt,
				})
			}
		case "event_msg":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			eventType := fieldString(payload, "type")
			role := ""
			switch eventType {
			case "user_message":
				role = "user"
			case "agent_message":
				role = "assistant"
			default:
				continue
			}
			text := fieldString(payload, "message")
			if strings.TrimSpace(text) == "" {
				text = contentText(fieldRaw(payload, "content"))
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			key := role + "\x00" + text
			if _, seen := messageSeen[key]; seen {
				continue
			}
			messageSeen[key] = struct{}{}
			drafts = append(drafts, collector.TurnDraft{
				Role:           roleOf(role),
				Model:          model,
				Content:        text,
				IsImportedSeed: foreign,
				OccurredAt:     occurredAt,
			})
		}
	}
	return drafts, session
}

func responseOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	if value := contentText(raw); value != "" {
		return value
	}
	return string(raw)
}
