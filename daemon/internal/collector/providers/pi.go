package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type PiFamily struct {
	KindName string
}

func (p PiFamily) Kind() string {
	if p.KindName == "" {
		return "pi"
	}
	return p.KindName
}

func (p PiFamily) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	kind := p.Kind()
	return walkSources(ctx, kind, roots, func(path string, head []byte) discovered {
		if !familyPathAllowed(kind, path) {
			return discovered{}
		}
		object, ok := decodeObject(head)
		if !ok || fieldString(object, "type") != "session" {
			return discovered{}
		}
		if object["createdAt"] != nil {
			return discovered{}
		}
		if object["timestamp"] == nil && object["title"] == nil && object["parentSession"] == nil &&
			object["branchedFrom"] == nil {
			return discovered{}
		}
		id := fieldString(object, "id")
		if id == "" {
			id = fallbackSessionID(path)
		}
		return discovered{
			NativeID:  id,
			CWD:       fieldString(object, "cwd"),
			GitBranch: fieldString(object, "gitBranch"),
			OK:        true,
		}
	})
}

func (p PiFamily) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	drafts, session := decodePiFamily(scan.Records, ref, p.Kind())
	delta := collector.DeltaFromScan(scan, drafts)
	delta.FallbackTime = session.StartedAt
	delta.Session = session
	return delta, nil
}

type piTool struct {
	name  string
	paths []string
}

func decodePiFamily(
	records []collector.Record,
	ref collector.SourceRef,
	kind string,
) ([]collector.TurnDraft, *collector.CollectedSession) {
	session := &collector.CollectedSession{
		HarnessKind:      kind,
		NativeSessionID:  ref.NativeSessionID,
		CWD:              ref.CWD,
		GitBranch:        ref.GitBranch,
		Origin:           ref.Origin,
		WorktreeToplevel: ref.WorktreeToplevel,
		Seed:             ref.Seed,
	}
	tools := make(map[string]piTool)
	drafts := make([]collector.TurnDraft, 0, len(records))
	var (
		model    string
		lastTime = session.StartedAt
	)

	for _, record := range records {
		if record.Skipped {
			continue
		}
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
		}
		entryType := fieldString(object, "type")
		message := nested(object, "message")
		occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
		if occurredAt.IsZero() && message != nil {
			occurredAt = timestampFromAny(fieldRaw(message, "timestamp"))
		}
		if occurredAt.IsZero() {
			occurredAt = lastTime
		} else {
			lastTime = occurredAt
		}
		if session.StartedAt.IsZero() {
			session.StartedAt = occurredAt
		}
		entryID := fieldString(object, "id")
		parentID := fieldString(object, "parentId")

		switch entryType {
		case "session":
			if value := fieldString(object, "id"); value != "" {
				session.NativeSessionID = value
			}
			if value := fieldString(object, "cwd"); value != "" {
				session.CWD = value
			}
			if value := fieldString(object, "title"); value != "" {
				session.Title = value
			}
			if value := fieldString(object, "version"); value != "" {
				session.HarnessVersion = value
			}
		case "title":
			if value := fieldString(object, "title"); value != "" {
				session.Title = value
			}
		case "session_info":
			if value := fieldString(object, "name"); value != "" {
				session.Title = value
			}
		case "model_change":
			if value := fieldString(object, "modelId"); value != "" {
				model = value
			}
		case "compaction":
			content := fieldString(object, "summary")
			if strings.TrimSpace(content) == "" {
				continue
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           collector.RoleCompaction,
				Content:        content,
				IsImportedSeed: false,
				OccurredAt:     occurredAt,
			})
		case "message":
			if message == nil {
				continue
			}
			drafts = appendPiMessage(drafts, message, entryID, parentID, model, tools, occurredAt)
		}
	}
	return drafts, session
}

func appendPiMessage(
	drafts []collector.TurnDraft,
	message jsonObject,
	entryID, parentID, fallbackModel string,
	tools map[string]piTool,
	occurredAt time.Time,
) []collector.TurnDraft {
	role := fieldString(message, "role")
	model := fieldString(message, "model")
	if model == "" {
		model = fallbackModel
	}
	contentRaw := fieldRaw(message, "content")
	switch role {
	case "user":
		if text := contentText(contentRaw); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          collector.RoleUser,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	case "assistant":
		blocks, ok := blocksOf(contentRaw)
		if !ok {
			if text := contentText(contentRaw); strings.TrimSpace(text) != "" {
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
			case "toolCall", "tool_call":
				name := fieldString(block, "name")
				callID := fieldString(block, "id")
				if callID == "" {
					callID = entryID + ":tool:" + itoa(index)
				}
				arguments := fieldRaw(block, "arguments")
				if len(arguments) == 0 {
					arguments = fieldRaw(block, "input")
				}
				content, structured := normalizeArguments(arguments)
				paths := toolPaths(structured)
				tools[callID] = piTool{name: name, paths: paths}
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
	case "toolResult", "tool_result":
		callID := fieldString(message, "toolCallId")
		if callID == "" {
			callID = fieldString(message, "tool_call_id")
		}
		info := tools[callID]
		var payload json.RawMessage
		if fieldBool(message, "isError") || fieldBool(message, "is_error") {
			payload = json.RawMessage(`{"is_error":true}`)
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     callID,
			ParentEntryID:     callID,
			Role:              collector.RoleToolResult,
			ToolName:          info.name,
			Content:           contentText(contentRaw),
			StructuredPayload: payload,
			FilesTouched:      info.paths,
			ToolTargets:       info.paths,
			OccurredAt:        occurredAt,
		})
	}
	return drafts
}
