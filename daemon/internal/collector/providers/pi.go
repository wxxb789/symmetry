package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	piFileTools  = setOf("read", "write", "edit", "apply_patch", "list", "glob", "grep", "view", "create")
	piShellTools = setOf("bash", "shell", "exec", "run")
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
		id := firstNonEmpty(fieldString(object, "id"), fallbackSessionID(path))
		return discovered{
			NativeID:       id,
			CWD:            fieldString(object, "cwd"),
			GitBranch:      fieldString(object, "gitBranch"),
			HarnessVersion: fieldString(object, "version"),
			OK:             id != "",
		}
	})
}

func (p PiFamily) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	kind := p.Kind()
	return parseJSONLSource(ctx, ref, cursor, func(
		records []collector.Record,
		ref collector.SourceRef,
		cursor collector.SourceCursor,
	) parseOutput {
		return decodePiFamily(records, ref, cursor, kind)
	})
}

type piContinuation struct {
	Tools *toolLedger `json:"tools,omitempty"`
	Model string      `json:"model,omitempty"`
}

func decodePiFamily(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	kind string,
) parseOutput {
	session := newCollectedSession(kind, ref)
	saved := piContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	model := saved.Model
	drafts := make([]collector.TurnDraft, 0, len(records))
	lastTime := session.StartedAt

	for _, record := range records {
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
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: piContinuation{Tools: tools, Model: model},
	}
}

func appendPiMessage(
	drafts []collector.TurnDraft,
	message jsonObject,
	entryID, parentID, fallbackModel string,
	tools *toolLedger,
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
				structured := normalizeArguments(fieldRaw(block, "arguments"))
				if structured == nil {
					structured = normalizeArguments(fieldRaw(block, "input"))
				}
				paths := toolPaths(structured)
				tools.put(callID, toolMeta{Name: name, Paths: paths})
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     entryID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					ToolClass:         piToolClass(name, structured),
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
		info := tools.get(callID)
		var payload json.RawMessage
		if fieldBool(message, "isError") || fieldBool(message, "is_error") {
			payload = json.RawMessage(`{"is_error":true}`)
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     resultEntryID(entryID, callID),
			ParentEntryID:     callID,
			Role:              collector.RoleToolResult,
			ToolName:          info.Name,
			ToolClass:         piToolClass(info.Name, nil),
			Content:           contentText(contentRaw),
			StructuredPayload: payload,
			FilesTouched:      info.Paths,
			ToolTargets:       info.Paths,
			OccurredAt:        occurredAt,
		})
	}
	return drafts
}

func piToolClass(name string, structured json.RawMessage) collector.ToolClass {
	switch {
	case nameIn(name, piFileTools):
		return collector.ToolClassFile
	case nameIn(name, piShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case isMCPToolName(name):
		return collector.ToolClassMCP
	default:
		return collector.ToolClassOther
	}
}
