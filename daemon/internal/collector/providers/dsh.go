package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type DSH struct{}

func (DSH) Kind() string { return "dsh" }

func (DSH) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "dsh", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok || fieldString(object, "type") != "session" {
			return discovered{}
		}
		if object["createdAt"] == nil || object["version"] == nil {
			return discovered{}
		}
		id := fieldString(object, "id")
		if id == "" {
			id = fallbackSessionID(path)
		}
		return discovered{
			NativeID: id,
			CWD:      fieldString(object, "cwd"),
			OK:       true,
		}
	})
}

func (DSH) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	drafts, session := decodeDSH(scan.Records, ref)
	delta := collector.DeltaFromScan(scan, drafts)
	delta.FallbackTime = session.StartedAt
	delta.Session = session
	return delta, nil
}

type dshTool struct {
	name  string
	paths []string
}

func decodeDSH(records []collector.Record, ref collector.SourceRef) ([]collector.TurnDraft, *collector.CollectedSession) {
	session := &collector.CollectedSession{
		HarnessKind:      "dsh",
		NativeSessionID:  ref.NativeSessionID,
		CWD:              ref.CWD,
		Origin:           ref.Origin,
		WorktreeToplevel: ref.WorktreeToplevel,
		Seed:             ref.Seed,
	}
	tools := make(map[string]dshTool)
	drafts := make([]collector.TurnDraft, 0, len(records))
	var (
		headerTime = time.Time{}
		seedLimit  int64
		seedActive bool
		lastTime   time.Time
	)

	for index, record := range records {
		if record.Skipped {
			continue
		}
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
		}
		eventType := fieldString(object, "type")
		if index == 0 && eventType == "session" {
			session.HarnessVersion = itoa(int(fieldInt(object, "version")))
			session.CWD = firstNonEmpty(fieldString(object, "cwd"), session.CWD)
			session.Title = fieldString(object, "title")
			if millis := fieldInt(object, "createdAt"); millis > 0 {
				headerTime = time.UnixMilli(millis).UTC()
				session.StartedAt = headerTime
				lastTime = headerTime
			}
			if parent := fieldString(object, "parentSession"); parent != "" {
				session.Seed = &collector.SeedLineage{SourceSessionID: parent}
			}
			seedActive = fieldBool(object, "isSeeded")
			seedLimit = fieldInt(object, "seedLength")
			continue
		}
		occurredAt := time.Time{}
		if millis := fieldInt(object, "time"); millis > 0 {
			occurredAt = time.UnixMilli(millis).UTC()
		}
		if occurredAt.IsZero() {
			occurredAt = lastTime
		} else {
			lastTime = occurredAt
		}
		seq := fieldInt(object, "seq")
		imported := seedActive && seedLimit > 0 && seq <= seedLimit
		if surface := fieldString(object, "surfaceOp"); surface != "" && surface != "append" {
			continue
		}
		data := nested(object, "data")
		switch eventType {
		case "user/message", "assistant/message", "tool/result":
			message := nested(data, "message")
			if message == nil {
				continue
			}
			role := fieldString(message, "role")
			model := fieldString(nested(message, "source"), "model")
			entryID := fieldString(message, "id")
			drafts = appendDSHMessage(drafts, message, role, model, entryID, tools, occurredAt, imported)
		case "tool/call":
			callID := fieldString(data, "callId")
			if callID == "" {
				continue
			}
			if _, seen := tools[callID]; seen {
				continue
			}
			name := fieldString(data, "name")
			arguments := fieldRaw(data, "arguments")
			content, structured := normalizeArguments(arguments)
			paths := toolPaths(structured)
			tools[callID] = dshTool{name: name, paths: paths}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID,
				Role:              collector.RoleToolCall,
				ToolName:          name,
				Content:           content,
				StructuredPayload: structured,
				FilesTouched:      paths,
				ToolTargets:       paths,
				IsImportedSeed:    imported,
				OccurredAt:        occurredAt,
			})
		case "compaction/summary":
			content := fieldString(data, "summary")
			if content == "" {
				content = contentText(fieldRaw(nested(data, "message"), "content"))
			}
			if strings.TrimSpace(content) == "" {
				continue
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  fieldString(nested(data, "message"), "id"),
				Role:           collector.RoleCompaction,
				Content:        content,
				IsImportedSeed: imported,
				OccurredAt:     occurredAt,
			})
		}
	}
	return drafts, session
}

func appendDSHMessage(
	drafts []collector.TurnDraft,
	message jsonObject,
	role, model, entryID string,
	tools map[string]dshTool,
	occurredAt time.Time,
	imported bool,
) []collector.TurnDraft {
	blocks, ok := blocksOf(fieldRaw(message, "content"))
	if !ok {
		return drafts
	}
	var textParts []string
	for _, block := range blocks {
		switch fieldString(block, "type") {
		case "text":
			if value := fieldString(block, "text"); value != "" {
				textParts = append(textParts, value)
			}
		case "tool-call":
			if role != "assistant" {
				continue
			}
			callID := fieldString(block, "id")
			name := fieldString(block, "name")
			arguments := fieldRaw(block, "arguments")
			content, structured := normalizeArguments(arguments)
			paths := toolPaths(structured)
			tools[callID] = dshTool{name: name, paths: paths}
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
				IsImportedSeed:    imported,
				OccurredAt:        occurredAt,
			})
		case "tool-result":
			callID := fieldString(block, "toolCallId")
			info := tools[callID]
			payload := json.RawMessage(nil)
			if value := fieldBool(block, "isError"); value {
				payload = json.RawMessage(`{"is_error":true}`)
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     entryID + ":" + callID,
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
		draftRole := collector.RoleUser
		if role == "assistant" {
			draftRole = collector.RoleAssistant
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:  entryID,
			ParentEntryID:  entryID,
			Role:           draftRole,
			Model:          model,
			Content:        text,
			IsImportedSeed: imported,
			OccurredAt:     occurredAt,
		})
	}
	return drafts
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
