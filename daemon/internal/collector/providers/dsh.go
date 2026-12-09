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
	Tools      *toolLedger `json:"tools,omitempty"`
	SeedActive bool        `json:"seed_active,omitempty"`
	SeedLimit  int64       `json:"seed_limit,omitempty"`
	Version    string      `json:"version,omitempty"`
	StartedAt  time.Time   `json:"started_at,omitempty"`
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
	if !saved.StartedAt.IsZero() {
		session.StartedAt = saved.StartedAt
	}
	lastTime := session.StartedAt

	for _, record := range records {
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
			if millis := fieldInt(object, "createdAt"); millis > 0 {
				headerTime := time.UnixMilli(millis).UTC()
				session.StartedAt = headerTime
				lastTime = headerTime
			}
			seedActive = fieldBool(object, "isSeeded") || seedActive
			if length := fieldInt(object, "seedLength"); length > 0 {
				seedLimit = length
			}
			continue
		}
		data := nested(object, "data")
		op, ok := dshSurfaceOp(fieldRaw(object, "surfaceOp"), fieldRaw(data, "surfaceOp"))
		if !ok {
			unsupported++
			continue
		}
		if op == "replace" {
			unsupported++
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
		imported := seedActive && seedLimit > 0 && seq > 0 && seq <= seedLimit

		switch eventType {
		case "user/message", "assistant/message", "tool/result":
			message := nested(data, "message")
			if message == nil {
				continue
			}
			role := fieldString(message, "role")
			model := fieldString(nested(message, "source"), "model")
			entryID := fieldString(message, "id")
			parentID := firstNonEmpty(fieldString(message, "parentId"), fieldString(message, "parentID"))
			drafts = appendDSHMessage(drafts, message, role, model, entryID, parentID, tools, occurredAt, imported)
		case "tool/call":
			callID := fieldString(data, "callId")
			if callID == "" {
				continue
			}
			if tools.seen(callID) {
				continue
			}
			name := fieldString(data, "name")
			structured := normalizeArguments(fieldRaw(data, "arguments"))
			paths := toolPaths(structured)
			tools.put(callID, toolMeta{Name: name, Paths: paths})
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID,
				Role:              collector.RoleToolCall,
				ToolName:          name,
				ToolClass:         dshToolClass(name, structured),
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
	return parseOutput{
		Session: session,
		Turns:   drafts,
		Continuation: dshContinuation{
			Tools: tools, SeedActive: seedActive, SeedLimit: seedLimit,
			Version: session.HarnessVersion, StartedAt: session.StartedAt,
		},
		Unsupported: unsupported,
	}
}

// dshSurfaceOp decodes the tagged native operation. Absent means append; a
// replacement object is never mistaken for an append.
func dshSurfaceOp(envelope, payload json.RawMessage) (string, bool) {
	if len(envelope) > 0 && string(envelope) != "null" {
		return dshSurfaceOpValue(envelope)
	}
	if len(payload) > 0 && string(payload) != "null" {
		return dshSurfaceOpValue(payload)
	}
	return "append", true
}

func dshSurfaceOpValue(raw json.RawMessage) (string, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return dshSurfaceOpString(text)
	}
	object, ok := decodeObject(raw)
	if !ok {
		return "", false
	}
	for _, key := range []string{"op", "type", "kind", "surfaceOp"} {
		if value := fieldString(object, key); value != "" {
			return dshSurfaceOpString(value)
		}
	}
	if fieldBool(object, "replace") || object["replacement"] != nil || fieldBool(object, "isReplacement") {
		return "replace", true
	}
	return "", false
}

func dshSurfaceOpString(text string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "", "append", "append_message", "appendmessage":
		return "append", true
	case "replace", "replacement", "revision", "update", "upsert", "rewrite":
		return "replace", true
	default:
		return "", false
	}
}

func appendDSHMessage(
	drafts []collector.TurnDraft,
	message jsonObject,
	role, model, entryID, parentID string,
	tools *toolLedger,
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
			structured := normalizeArguments(fieldRaw(block, "arguments"))
			paths := toolPaths(structured)
			tools.put(callID, toolMeta{Name: name, Paths: paths})
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID,
				ParentEntryID:     entryID,
				Role:              collector.RoleToolCall,
				Model:             model,
				ToolName:          name,
				ToolClass:         dshToolClass(name, structured),
				StructuredPayload: structured,
				FilesTouched:      paths,
				ToolTargets:       paths,
				IsImportedSeed:    imported,
				OccurredAt:        occurredAt,
			})
		case "tool-result":
			callID := fieldString(block, "toolCallId")
			info := tools.get(callID)
			payload := json.RawMessage(nil)
			if fieldBool(block, "isError") {
				payload = json.RawMessage(`{"is_error":true}`)
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     dshResultID(entryID, callID),
				ParentEntryID:     callID,
				Role:              collector.RoleToolResult,
				ToolName:          info.Name,
				ToolClass:         dshToolClass(info.Name, nil),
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
		if resolved, ok := roleOf(role); ok {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           resolved,
				Model:          model,
				Content:        text,
				IsImportedSeed: imported,
				OccurredAt:     occurredAt,
			})
		}
	}
	return drafts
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

func dshToolClass(name string, structured json.RawMessage) collector.ToolClass {
	switch {
	case nameIn(name, dshFileTools):
		return collector.ToolClassFile
	case nameIn(name, dshShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case isMCPToolName(name):
		return collector.ToolClassMCP
	default:
		return collector.ToolClassOther
	}
}
