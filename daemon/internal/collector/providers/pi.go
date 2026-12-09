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
	piWriteTools = setOf("write", "edit", "apply_patch", "create")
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

// piContinuation persists only opaque call keys/offsets and the model_change
// byte offset (never raw model/tool/target strings).
type piContinuation struct {
	Tools          *toolLedger `json:"t,omitempty"`
	ModelOffset    int64       `json:"mo,omitempty"`
	HasModelOffset bool        `json:"hm,omitempty"`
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
	modelOffset := saved.ModelOffset
	hasModelOffset := saved.HasModelOffset
	model := ""
	if hasModelOffset {
		model = reconstructPiModel(ref.Path, modelOffset, cursor.FileID)
	}
	drafts := make([]collector.TurnDraft, 0, len(records))
	lastTime := session.StartedAt
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		lastTime = cursor.Session.StartedAt
	}

	for _, record := range records {
		beforeDrafts := len(drafts)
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
		if session.StartedAt.IsZero() && cursor.Session == nil && !occurredAt.IsZero() {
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
				modelOffset = record.Offset
				hasModelOffset = true
			}
		case "compaction":
			content := fieldString(object, "summary")
			if strings.TrimSpace(content) == "" {
				continue
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   entryID,
				ParentEntryID:   parentID,
				Role:            collector.RoleCompaction,
				Content:         content,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		case "message":
			if message == nil {
				continue
			}
			drafts = appendPiMessage(drafts, ref.Path, cursor.FileID, record, message, entryID, parentID, model, tools, occurredAt)
		}
		stampRecordCheckpoint(drafts, beforeDrafts, record, piContinuation{
			Tools:          tools,
			ModelOffset:    modelOffset,
			HasModelOffset: hasModelOffset,
		})
	}
	return parseOutput{
		Session: session,
		Turns:   drafts,
		Continuation: piContinuation{
			Tools:          tools,
			ModelOffset:    modelOffset,
			HasModelOffset: hasModelOffset,
		},
		Unsupported: tools.lostCount(),
	}
}

func appendPiMessage(
	drafts []collector.TurnDraft,
	sourcePath string,
	expectedFileID string,
	record collector.Record,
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
				NativeEntryID:   entryID,
				ParentEntryID:   parentID,
				Role:            collector.RoleUser,
				Content:         text,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		}
	case "assistant":
		blocks, ok := blocksOf(contentRaw)
		if !ok {
			if text := contentText(contentRaw); strings.TrimSpace(text) != "" {
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:   entryID,
					ParentEntryID:   parentID,
					Role:            collector.RoleAssistant,
					Model:           model,
					Content:         text,
					OccurredAt:      occurredAt,
					SourceOffsetEnd: record.EndOffset,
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
				class := piToolClass(name, block, structured)
				allowMissing := class == collector.ToolClassFile && nameIn(name, piWriteTools)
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
					OccurredAt:        occurredAt,
					SourceOffsetEnd:   record.EndOffset,
				})
			}
		}
		if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   entryID,
				ParentEntryID:   parentID,
				Role:            collector.RoleAssistant,
				Model:           model,
				Content:         text,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		}
	case "toolResult", "tool_result":
		callID := fieldString(message, "toolCallId")
		if callID == "" {
			callID = fieldString(message, "tool_call_id")
		}
		info, resolved := tools.resolve(callID, true, sourcePath, expectedFileID, reconstructPiCall)
		class := collector.ToolClassOther
		if resolved {
			class = info.Class
		}
		var payload json.RawMessage
		if fieldBool(message, "isError") || fieldBool(message, "is_error") {
			payload = json.RawMessage(`{"is_error":true}`)
		}
		content, structuredOut := decodeStructuredOrText(contentRaw)
		if len(structuredOut) > 0 && len(payload) == 0 {
			payload = structuredOut
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     codexResultEntryID(entryID, callID),
			ParentEntryID:     callID,
			Role:              collector.RoleToolResult,
			ToolName:          info.Name,
			ToolClass:         class,
			Content:           content,
			StructuredPayload: payload,
			FilesTouched:      targetPaths(info.Targets),
			ToolTargets:       info.Targets,
			TargetOverflow:    info.Overflow,
			OccurredAt:        occurredAt,
			SourceOffsetEnd:   record.EndOffset,
		})
	}
	return drafts
}

func reconstructPiModel(path string, offset int64, expectedFileID string) string {
	if path == "" || offset < 0 {
		return ""
	}
	line, err := readRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "model_change" {
		return ""
	}
	return fieldString(object, "modelId")
}

func reconstructPiCall(line []byte, callID string) (toolCallInfo, bool) {
	object, ok := decodeObject(line)
	if !ok {
		return toolCallInfo{}, false
	}
	entryID := fieldString(object, "id")
	blocks, ok := blocksOf(fieldRaw(nested(object, "message"), "content"))
	if !ok {
		return toolCallInfo{}, false
	}
	for index, block := range blocks {
		btype := fieldString(block, "type")
		if btype != "toolCall" && btype != "tool_call" {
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
		structured := normalizeArguments(fieldRaw(block, "arguments"))
		if structured == nil {
			structured = normalizeArguments(fieldRaw(block, "input"))
		}
		class := piToolClass(name, block, structured)
		allowMissing := class == collector.ToolClassFile && nameIn(name, piWriteTools)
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

func piToolClass(name string, block jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case hasMCPMetadata(block), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, piShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case nameIn(name, piFileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}
