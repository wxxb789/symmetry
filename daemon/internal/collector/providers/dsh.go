package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	dshFileTools  = setOf("read", "write", "edit", "apply_patch", "patch", "list", "glob", "grep", "view")
	dshWriteTools = setOf("write", "edit", "apply_patch", "patch")
	dshShellTools = setOf("bash", "shell", "exec", "run", "terminal")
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
		id := firstNonEmpty(fieldString(object, "id"), fallbackSessionID(path))
		return discovered{
			NativeID:       id,
			CWD:            fieldString(object, "cwd"),
			HarnessVersion: itoa(int(fieldInt(object, "version"))),
			OK:             id != "",
		}
	})
}

func (DSH) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	return parseJSONLSource(ctx, ref, cursor, decodeDSH)
}

type dshContinuation struct {
	Tools      *toolLedger `json:"t,omitempty"`
	SeedActive bool        `json:"sa,omitempty"`
	SeedLimit  int64       `json:"sl,omitempty"`
}

func decodeDSH(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput {
	session := newCollectedSession("dsh", ref)
	saved := dshContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	drafts := make([]collector.TurnDraft, 0, len(records))
	unsupported := 0
	seedActive := saved.SeedActive
	seedLimit := saved.SeedLimit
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
		eventType := fieldString(object, "type")
		if eventType == "session" {
			if version := fieldInt(object, "version"); version > 0 {
				session.HarnessVersion = itoa(int(version))
			}
			session.Title = firstNonEmpty(fieldString(object, "title"), session.Title)
			if headerTime := timestampFromAny(fieldRaw(object, "createdAt")); !headerTime.IsZero() {
				if session.StartedAt.IsZero() && cursor.Session == nil {
					session.StartedAt = headerTime
				}
				lastTime = headerTime
			}
			seedActive = fieldBool(object, "isSeeded") || seedActive
			if length := fieldInt(object, "seedLength"); length > 0 {
				seedLimit = length
			}
			continue
		}

		data := nested(object, "data")
		surface := dshIsSurfaceEvent(eventType)
		if surface {
			op, valid := dshOuterSurfaceOp(fieldRaw(object, "surfaceOp"))
			if !valid || op == "replace" {
				unsupported++
				continue
			}
		} else if raw := fieldRaw(object, "surfaceOp"); len(raw) > 0 && string(raw) != "null" {
			unsupported++
			continue
		}

		occurredAt := timestampFromAny(fieldRaw(object, "time"))
		if occurredAt.IsZero() {
			occurredAt = lastTime
		} else {
			lastTime = occurredAt
		}
		seq := fieldInt(object, "seq")
		imported := seedActive && seedLimit > 0 && seq > 0 && seq <= seedLimit

		switch eventType {
		case "user/message", "assistant/message", "tool/result":
			message := nested(data, "message")
			if message == nil {
				unsupported++
				continue
			}
			role := fieldString(message, "role")
			if !dshEventMessageValid(eventType, message, role) {
				unsupported++
				continue
			}
			model := fieldString(nested(message, "source"), "model")
			entryID := fieldString(message, "id")
			parentID := firstNonEmpty(fieldString(message, "parentId"), fieldString(message, "parentID"))
			drafts = appendDSHMessage(drafts, ref.Path, cursor.FileID, record, eventType, message, role, model, entryID, parentID, tools, occurredAt, imported)
		case "tool/call":
			callID := fieldString(data, "callId")
			if callID == "" || tools.has(callID) {
				continue
			}
			name := fieldString(data, "name")
			structured := normalizeArguments(fieldRaw(data, "arguments"))
			class := dshToolClass(name, data, structured)
			allowMissing := class == collector.ToolClassFile && nameIn(name, dshWriteTools)
			extracted := extractToolTargets(name, structured, allowMissing)
			tools.record(callID, record, toolCallInfo{
				Name:     name,
				Class:    class,
				Targets:  extracted.Targets,
				Overflow: extracted.Overflow,
			})
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID,
				Role:              collector.RoleToolCall,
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
		case "compaction/summary":
			content := fieldString(data, "summary")
			if content == "" {
				content = contentText(fieldRaw(nested(data, "message"), "content"))
			}
			if strings.TrimSpace(content) == "" {
				continue
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   fieldString(nested(data, "message"), "id"),
				Role:            collector.RoleCompaction,
				Content:         content,
				NativeSeedHint:  imported,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		}
		stampRecordCheckpoint(drafts, beforeDrafts, record, dshContinuation{
			Tools:      tools,
			SeedActive: seedActive,
			SeedLimit:  seedLimit,
		})
	}
	return parseOutput{
		Session: session,
		Turns:   drafts,
		Continuation: dshContinuation{
			Tools:      tools,
			SeedActive: seedActive,
			SeedLimit:  seedLimit,
		},
		Unsupported: unsupported + tools.lostCount(),
	}
}

func dshIsSurfaceEvent(eventType string) bool {
	switch eventType {
	case "user/message", "assistant/message", "tool/result", "compaction/summary":
		return true
	default:
		return false
	}
}

// dshEventMessageValid validates the event-type/message-role pairing across
// witnessed DSH schema versions while rejecting "system" and forged roles:
//   - user/message: role == "user"
//   - assistant/message: role == "assistant"
//   - tool/result:
//   - v2–v4: role in ("tool", "toolResult", "tool_result")
//   - v0 native: role == "user" AND source.kind == "tool"
func dshEventMessageValid(eventType string, message jsonObject, role string) bool {
	switch eventType {
	case "user/message":
		return role == "user"
	case "assistant/message":
		return role == "assistant"
	case "tool/result":
		if role == "tool" || role == "toolResult" || role == "tool_result" {
			return true
		}
		if role == "user" && fieldString(nested(message, "source"), "kind") == "tool" {
			return true
		}
		return false
	default:
		return false
	}
}

// dshOuterSurfaceOp strictly validates the required outer envelope surfaceOp
// per the native DeepSeek Harness format:
//   - "append" -> ("append", true)
//   - {"op":"replace","start":N,"end":M} or {"op":"replace","startSeq":N,"endSeq":M} -> ("replace", true)
//   - absent, null, empty, nested, or unknown shapes -> ("", false)
func dshOuterSurfaceOp(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text == "append" {
			return "append", true
		}
		return "", false
	}
	object, ok := decodeObject(raw)
	if !ok {
		return "", false
	}
	if fieldString(object, "op") == "replace" {
		hasStartEnd := object["start"] != nil && object["end"] != nil && len(object) == 3
		hasSeqRange := object["startSeq"] != nil && object["endSeq"] != nil && len(object) == 3
		if hasStartEnd || hasSeqRange {
			return "replace", true
		}
	}
	return "", false
}

func appendDSHMessage(
	drafts []collector.TurnDraft,
	sourcePath string,
	expectedFileID string,
	record collector.Record,
	eventType string,
	message jsonObject,
	role, model, entryID, parentID string,
	tools *toolLedger,
	occurredAt time.Time,
	imported bool,
) []collector.TurnDraft {
	blocks, ok := blocksOf(fieldRaw(message, "content"))
	if !ok {
		if eventType == "tool/result" {
			if msgCallID := firstNonEmpty(fieldString(message, "toolCallId"), fieldString(message, "tool_call_id")); msgCallID != "" {
				content, structuredOut := decodeStructuredOrText(fieldRaw(message, "content"))
				if strings.TrimSpace(content) != "" || len(structuredOut) > 0 {
					drafts = appendDSHToolResult(drafts, sourcePath, expectedFileID, record.EndOffset, entryID, msgCallID, content, structuredOut, fieldBool(message, "isError"), tools, occurredAt, imported)
				}
			}
		}
		return drafts
	}
	var textParts []string
	emittedToolResult := false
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
			structured := normalizeArguments(fieldRaw(block, "arguments"))
			class := dshToolClass(name, block, structured)
			allowMissing := class == collector.ToolClassFile && nameIn(name, dshWriteTools)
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
		case "tool-result":
			if eventType != "tool/result" {
				continue
			}
			callID := firstNonEmpty(fieldString(block, "toolCallId"), fieldString(message, "toolCallId"))
			content, structuredOut := decodeStructuredOrText(fieldRaw(block, "content"))
			isErr := fieldBool(block, "isError") || fieldBool(message, "isError")
			drafts = appendDSHToolResult(drafts, sourcePath, expectedFileID, record.EndOffset, entryID, callID, content, structuredOut, isErr, tools, occurredAt, imported)
			emittedToolResult = true
		}
	}
	text := strings.Join(textParts, "\n")
	if eventType == "tool/result" {
		// DSH v4 carries role:"tool", message-level toolCallId, and text content blocks.
		if !emittedToolResult && strings.TrimSpace(text) != "" {
			if callID := firstNonEmpty(fieldString(message, "toolCallId"), fieldString(message, "tool_call_id")); callID != "" {
				drafts = appendDSHToolResult(drafts, sourcePath, expectedFileID, record.EndOffset, entryID, callID, text, nil, fieldBool(message, "isError"), tools, occurredAt, imported)
			}
		}
		return drafts
	}
	if strings.TrimSpace(text) != "" {
		if resolved, ok := roleOf(role); ok {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   entryID,
				ParentEntryID:   parentID,
				Role:            resolved,
				Model:           model,
				Content:         text,
				NativeSeedHint:  imported,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		}
	}
	return drafts
}

func appendDSHToolResult(
	drafts []collector.TurnDraft,
	sourcePath string,
	expectedFileID string,
	offsetEnd int64,
	entryID, callID, content string,
	structuredOut json.RawMessage,
	isError bool,
	tools *toolLedger,
	occurredAt time.Time,
	imported bool,
) []collector.TurnDraft {
	info, resolved := tools.resolve(callID, true, sourcePath, expectedFileID, reconstructDSHCall)
	class := collector.ToolClassOther
	if resolved {
		class = info.Class
	}
	payload := json.RawMessage(nil)
	if isError {
		payload = json.RawMessage(`{"is_error":true}`)
	}
	if len(structuredOut) > 0 && len(payload) == 0 {
		payload = structuredOut
	}
	return append(drafts, collector.TurnDraft{
		NativeEntryID:     dshResultID(entryID, callID),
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
		SourceOffsetEnd:   offsetEnd,
	})
}

func reconstructDSHCall(line []byte, callID string) (toolCallInfo, bool) {
	object, ok := decodeObject(line)
	if !ok {
		return toolCallInfo{}, false
	}
	data := nested(object, "data")
	if fieldString(object, "type") == "tool/call" {
		if fieldString(data, "callId") != callID {
			return toolCallInfo{}, false
		}
		name := fieldString(data, "name")
		structured := normalizeArguments(fieldRaw(data, "arguments"))
		class := dshToolClass(name, data, structured)
		allowMissing := class == collector.ToolClassFile && nameIn(name, dshWriteTools)
		extracted := extractToolTargets(name, structured, allowMissing)
		return toolCallInfo{
			Name:     name,
			Class:    class,
			Targets:  extracted.Targets,
			Overflow: extracted.Overflow,
		}, true
	}
	blocks, ok := blocksOf(fieldRaw(nested(data, "message"), "content"))
	if !ok {
		return toolCallInfo{}, false
	}
	for _, block := range blocks {
		if fieldString(block, "type") != "tool-call" || fieldString(block, "id") != callID {
			continue
		}
		name := fieldString(block, "name")
		structured := normalizeArguments(fieldRaw(block, "arguments"))
		class := dshToolClass(name, block, structured)
		allowMissing := class == collector.ToolClassFile && nameIn(name, dshWriteTools)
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

func dshResultID(entryID, callID string) string {
	if entryID == "" {
		return callID + ":result"
	}
	if callID == "" {
		return entryID
	}
	return entryID + ":" + callID
}

func dshToolClass(name string, block jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case hasMCPMetadata(block), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, dshShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case nameIn(name, dshFileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}
