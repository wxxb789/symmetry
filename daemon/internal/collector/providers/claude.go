package providers

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type Claude struct{}

func (Claude) Kind() string { return "claude" }

func (Claude) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "claude", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok {
			return discovered{}
		}
		if fieldString(object, "sessionId") == "" && fieldString(object, "uuid") == "" &&
			fieldString(object, "leafUuid") == "" {
			return discovered{}
		}
		return discovered{
			NativeID:  fallbackSessionID(path),
			CWD:       fieldString(object, "cwd"),
			GitBranch: fieldString(object, "gitBranch"),
			OK:        true,
		}
	})
}

func (Claude) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	drafts, session := decodeClaude(scan.Records, ref)
	delta := collector.DeltaFromScan(scan, drafts)
	delta.FallbackTime = session.StartedAt
	delta.Session = session
	return delta, nil
}

type claudeTool struct {
	name  string
	paths []string
}

func decodeClaude(records []collector.Record, ref collector.SourceRef) ([]collector.TurnDraft, *collector.CollectedSession) {
	session := &collector.CollectedSession{
		HarnessKind:      "claude",
		NativeSessionID:  ref.NativeSessionID,
		CWD:              ref.CWD,
		GitBranch:        ref.GitBranch,
		Origin:           ref.Origin,
		WorktreeToplevel: ref.WorktreeToplevel,
		Seed:             ref.Seed,
	}
	tools := make(map[string]claudeTool)
	drafts := make([]collector.TurnDraft, 0, len(records))
	var lastTime = session.StartedAt

	for _, record := range records {
		if record.Skipped {
			continue
		}
		object, ok := decodeObject(record.Line)
		if !ok || fieldBool(object, "isMeta") {
			continue
		}
		if cwd := fieldString(object, "cwd"); cwd != "" {
			session.CWD = cwd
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
		if role != "user" && role != "assistant" {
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
					Role:           roleOf(role),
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
				content, payload := normalizeArguments(input)
				paths := toolPaths(input)
				callID := fieldString(block, "id")
				if callID == "" {
					callID = entryID + ":tool:" + itoa(index)
				}
				tools[callID] = claudeTool{name: name, paths: paths}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     entryID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					Content:           content,
					StructuredPayload: payload,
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
				info := tools[callID]
				var payload json.RawMessage
				if fieldBool(block, "is_error") {
					payload = json.RawMessage(`{"is_error":true}`)
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          info.name,
					Content:           contentText(fieldRaw(block, "content")),
					StructuredPayload: payload,
					FilesTouched:      info.paths,
					ToolTargets:       info.paths,
					IsImportedSeed:    imported,
					OccurredAt:        occurredAt,
				})
			}
		}
		if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           roleOf(role),
				Model:          model,
				Content:        text,
				IsImportedSeed: imported,
				OccurredAt:     occurredAt,
			})
		}
	}
	return drafts, session
}

func roleOf(role string) collector.Role {
	if role == "assistant" {
		return collector.RoleAssistant
	}
	return collector.RoleUser
}
