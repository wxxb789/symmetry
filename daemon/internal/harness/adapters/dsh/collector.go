package dsh

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

var (
	fileTools  = native.SetOf("read", "write", "edit", "apply_patch", "patch", "list", "glob", "grep", "view")
	writeTools = native.SetOf("write", "edit", "apply_patch", "patch")
	shellTools = native.SetOf("bash", "shell", "exec", "run", "terminal")
)

// Collector returns the DSH transcript collector provider.
func Collector() collector.Provider { return Provider{} }

type Provider struct{}

func (Provider) Kind() string { return "dsh" }

func (Provider) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return native.WalkSources(ctx, "dsh", roots, func(path string, head []byte) native.Discovered {
		object, ok := native.DecodeObject(head)
		if !ok || native.FieldString(object, "type") != "session" {
			return native.Discovered{}
		}
		if object["createdAt"] == nil || object["version"] == nil {
			return native.Discovered{}
		}
		id := native.FirstNonEmpty(native.FieldString(object, "id"), native.FallbackSessionID(path))
		return native.Discovered{
			NativeID:       id,
			CWD:            native.FieldString(object, "cwd"),
			HarnessVersion: native.Itoa(int(native.FieldInt(object, "version"))),
			OK:             id != "",
		}
	})
}

func (Provider) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	return collector.DecodeLines(ctx, ref, cursor, decoder{}, budget)
}

type decoder struct{}

func (decoder) Kind() string { return "dsh" }

func (decoder) Open(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) (collector.DecoderSession, error) {
	return newSession(ref, cursor, rewritten), nil
}

type continuation struct {
	Tools      *native.ToolLedger `json:"t,omitempty"`
	SeedActive bool               `json:"sa,omitempty"`
	SeedLimit  int64              `json:"sl,omitempty"`
}

type session struct {
	ref         collector.SourceRef
	cursor      collector.SourceCursor
	session     *collector.CollectedSession
	tools       *native.ToolLedger
	seedActive  bool
	seedLimit   int64
	lastTime    time.Time
	unsupported int
}

func newSession(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) *session {
	saved := continuation{}
	if rewritten {
		cursor.Continuation = nil
	} else {
		native.DecodeContinuation(cursor, &saved)
	}
	s := &session{
		ref:        ref,
		cursor:     cursor,
		session:    native.NewCollectedSession("dsh", ref),
		tools:      native.NewToolLedger(saved.Tools),
		seedActive: saved.SeedActive,
		seedLimit:  saved.SeedLimit,
	}
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		s.lastTime = cursor.Session.StartedAt
	}
	return s
}

func (s *session) Decode(record collector.Record, _ collector.DecodeRecordContext) (collector.DecodeStep, error) {
	drafts := make([]collector.TurnDraft, 0, 1)
	object, ok := native.DecodeObject(record.Line)
	if ok {
		s.decodeObject(object, record, &drafts)
	}
	return collector.DecodeStep{Drafts: drafts, State: s.Continuation()}, nil
}

func (s *session) decodeObject(object native.JSONObject, record collector.Record, drafts *[]collector.TurnDraft) {
	eventType := native.FieldString(object, "type")
	if eventType == "session" {
		if version := native.FieldInt(object, "version"); version > 0 {
			s.session.HarnessVersion = native.Itoa(int(version))
		}
		s.session.Title = native.FirstNonEmpty(native.FieldString(object, "title"), s.session.Title)
		if headerTime := native.TimestampFromAny(native.FieldRaw(object, "createdAt")); !headerTime.IsZero() {
			if s.session.StartedAt.IsZero() && s.cursor.Session == nil {
				s.session.StartedAt = headerTime
			}
			s.lastTime = headerTime
		}
		s.seedActive = native.FieldBool(object, "isSeeded") || s.seedActive
		if length := native.FieldInt(object, "seedLength"); length > 0 {
			s.seedLimit = length
		}
		return
	}

	data := native.Nested(object, "data")
	surface := dshIsSurfaceEvent(eventType)
	if surface {
		op, valid := dshOuterSurfaceOp(native.FieldRaw(object, "surfaceOp"))
		if !valid || op == "replace" {
			s.unsupported++
			return
		}
	} else if raw := native.FieldRaw(object, "surfaceOp"); len(raw) > 0 && string(raw) != "null" {
		s.unsupported++
		return
	}

	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "time"))
	if occurredAt.IsZero() {
		occurredAt = s.lastTime
	} else {
		s.lastTime = occurredAt
	}
	seq := native.FieldInt(object, "seq")
	imported := s.seedActive && s.seedLimit > 0 && seq > 0 && seq <= s.seedLimit

	switch eventType {
	case "user/message", "assistant/message", "tool/result":
		message := native.Nested(data, "message")
		if message == nil {
			s.unsupported++
			return
		}
		role := native.FieldString(message, "role")
		if !dshEventMessageValid(eventType, message, role) {
			s.unsupported++
			return
		}
		model := native.FieldString(native.Nested(message, "source"), "model")
		entryID := native.FieldString(message, "id")
		parentID := native.FirstNonEmpty(native.FieldString(message, "parentId"), native.FieldString(message, "parentID"))
		*drafts = s.appendMessage(*drafts, record, eventType, message, role, model, entryID, parentID, occurredAt, imported)
	case "tool/call":
		callID := native.FieldString(data, "callId")
		if callID == "" || s.tools.Has(callID) {
			return
		}
		name := native.FieldString(data, "name")
		structured := native.NormalizeArguments(native.FieldRaw(data, "arguments"))
		class := dshToolClass(name, data, structured)
		allowMissing := class == collector.ToolClassFile && native.NameIn(name, writeTools)
		extracted := native.ExtractToolTargets(name, structured, allowMissing)
		s.tools.Record(callID, record, native.ToolCallInfo{
			Name:     name,
			Class:    class,
			Targets:  extracted.Targets,
			Overflow: extracted.Overflow,
		})
		*drafts = append(*drafts, collector.TurnDraft{
			NativeEntryID:     callID,
			Role:              collector.RoleToolCall,
			ToolName:          name,
			ToolClass:         class,
			StructuredPayload: structured,
			FilesTouched:      native.TargetPaths(extracted.Targets),
			ToolTargets:       extracted.Targets,
			TargetOverflow:    extracted.Overflow,
			NativeSeedHint:    imported,
			OccurredAt:        occurredAt,
		})
	case "compaction/summary":
		content := native.FieldString(data, "summary")
		if content == "" {
			content = native.ContentText(native.FieldRaw(native.Nested(data, "message"), "content"))
		}
		if strings.TrimSpace(content) == "" {
			return
		}
		*drafts = append(*drafts, collector.TurnDraft{
			NativeEntryID:  native.FieldString(native.Nested(data, "message"), "id"),
			Role:           collector.RoleCompaction,
			Content:        content,
			NativeSeedHint: imported,
			OccurredAt:     occurredAt,
		})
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
func dshEventMessageValid(eventType string, message native.JSONObject, role string) bool {
	switch eventType {
	case "user/message":
		return role == "user"
	case "assistant/message":
		return role == "assistant"
	case "tool/result":
		if role == "tool" || role == "toolResult" || role == "tool_result" {
			return true
		}
		if role == "user" && native.FieldString(native.Nested(message, "source"), "kind") == "tool" {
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
	object, ok := native.DecodeObject(raw)
	if !ok {
		return "", false
	}
	if native.FieldString(object, "op") == "replace" {
		hasStartEnd := object["start"] != nil && object["end"] != nil && len(object) == 3
		hasSeqRange := object["startSeq"] != nil && object["endSeq"] != nil && len(object) == 3
		if hasStartEnd || hasSeqRange {
			return "replace", true
		}
	}
	return "", false
}

func (s *session) appendMessage(
	drafts []collector.TurnDraft,
	record collector.Record,
	eventType string,
	message native.JSONObject,
	role, model, entryID, parentID string,
	occurredAt time.Time,
	imported bool,
) []collector.TurnDraft {
	blocks, ok := native.BlocksOf(native.FieldRaw(message, "content"))
	if !ok {
		if eventType == "tool/result" {
			if msgCallID := native.FirstNonEmpty(native.FieldString(message, "toolCallId"), native.FieldString(message, "tool_call_id")); msgCallID != "" {
				content, structuredOut := native.DecodeStructuredOrText(native.FieldRaw(message, "content"))
				if strings.TrimSpace(content) != "" || len(structuredOut) > 0 {
					drafts = s.appendToolResult(drafts, entryID, msgCallID, content, structuredOut, native.FieldBool(message, "isError"), occurredAt, imported)
				}
			}
		}
		return drafts
	}
	var textParts []string
	emittedToolResult := false
	for _, block := range blocks {
		switch native.FieldString(block, "type") {
		case "text":
			if value := native.FieldString(block, "text"); value != "" {
				textParts = append(textParts, value)
			}
		case "tool-call":
			if role != "assistant" {
				continue
			}
			callID := native.FieldString(block, "id")
			name := native.FieldString(block, "name")
			structured := native.NormalizeArguments(native.FieldRaw(block, "arguments"))
			class := dshToolClass(name, block, structured)
			allowMissing := class == collector.ToolClassFile && native.NameIn(name, writeTools)
			extracted := native.ExtractToolTargets(name, structured, allowMissing)
			s.tools.Record(callID, record, native.ToolCallInfo{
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
				FilesTouched:      native.TargetPaths(extracted.Targets),
				ToolTargets:       extracted.Targets,
				TargetOverflow:    extracted.Overflow,
				NativeSeedHint:    imported,
				OccurredAt:        occurredAt,
			})
		case "tool-result":
			if eventType != "tool/result" {
				continue
			}
			callID := native.FirstNonEmpty(native.FieldString(block, "toolCallId"), native.FieldString(message, "toolCallId"))
			content, structuredOut := native.DecodeStructuredOrText(native.FieldRaw(block, "content"))
			isErr := native.FieldBool(block, "isError") || native.FieldBool(message, "isError")
			drafts = s.appendToolResult(drafts, entryID, callID, content, structuredOut, isErr, occurredAt, imported)
			emittedToolResult = true
		}
	}
	text := strings.Join(textParts, "\n")
	if eventType == "tool/result" {
		// DSH v4 carries role:"tool", message-level toolCallId, and text content blocks.
		if !emittedToolResult && strings.TrimSpace(text) != "" {
			if callID := native.FirstNonEmpty(native.FieldString(message, "toolCallId"), native.FieldString(message, "tool_call_id")); callID != "" {
				drafts = s.appendToolResult(drafts, entryID, callID, text, nil, native.FieldBool(message, "isError"), occurredAt, imported)
			}
		}
		return drafts
	}
	if strings.TrimSpace(text) != "" {
		if resolved, ok := native.RoleOf(role); ok {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           resolved,
				Model:          model,
				Content:        text,
				NativeSeedHint: imported,
				OccurredAt:     occurredAt,
			})
		}
	}
	return drafts
}

func (s *session) appendToolResult(
	drafts []collector.TurnDraft,
	entryID, callID, content string,
	structuredOut json.RawMessage,
	isError bool,
	occurredAt time.Time,
	imported bool,
) []collector.TurnDraft {
	info, resolved := s.tools.Resolve(callID, true, s.ref.Path, s.cursor.FileID, reconstructDSHCall)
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
		FilesTouched:      native.TargetPaths(info.Targets),
		ToolTargets:       info.Targets,
		TargetOverflow:    info.Overflow,
		NativeSeedHint:    imported,
		OccurredAt:        occurredAt,
	})
}

func reconstructDSHCall(line []byte, callID string) (native.ToolCallInfo, bool) {
	object, ok := native.DecodeObject(line)
	if !ok {
		return native.ToolCallInfo{}, false
	}
	data := native.Nested(object, "data")
	if native.FieldString(object, "type") == "tool/call" {
		if native.FieldString(data, "callId") != callID {
			return native.ToolCallInfo{}, false
		}
		name := native.FieldString(data, "name")
		structured := native.NormalizeArguments(native.FieldRaw(data, "arguments"))
		class := dshToolClass(name, data, structured)
		allowMissing := class == collector.ToolClassFile && native.NameIn(name, writeTools)
		extracted := native.ExtractToolTargets(name, structured, allowMissing)
		return native.ToolCallInfo{
			Name:     name,
			Class:    class,
			Targets:  extracted.Targets,
			Overflow: extracted.Overflow,
		}, true
	}
	blocks, ok := native.BlocksOf(native.FieldRaw(native.Nested(data, "message"), "content"))
	if !ok {
		return native.ToolCallInfo{}, false
	}
	for _, block := range blocks {
		if native.FieldString(block, "type") != "tool-call" || native.FieldString(block, "id") != callID {
			continue
		}
		name := native.FieldString(block, "name")
		structured := native.NormalizeArguments(native.FieldRaw(block, "arguments"))
		class := dshToolClass(name, block, structured)
		allowMissing := class == collector.ToolClassFile && native.NameIn(name, writeTools)
		extracted := native.ExtractToolTargets(name, structured, allowMissing)
		return native.ToolCallInfo{
			Name:     name,
			Class:    class,
			Targets:  extracted.Targets,
			Overflow: extracted.Overflow,
		}, true
	}
	return native.ToolCallInfo{}, false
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

func dshToolClass(name string, block native.JSONObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case native.HasMCPMetadata(block), native.IsMCPToolName(name):
		return collector.ToolClassMCP
	case native.NameIn(name, shellTools), native.HasCommandArgument(structured):
		return collector.ToolClassShell
	case native.NameIn(name, fileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func (s *session) Finish(bool, collector.DecodeRecordContext) (collector.DecodeStep, error) {
	return collector.DecodeStep{}, nil
}

func (s *session) Materialize(collector.DeferredSegment, []byte) (collector.Materialized, error) {
	return collector.Materialized{}, collector.ErrDeferredTerminal
}

func (s *session) Reconcile(continuation collector.DecoderState, _ []collector.DeferredSegment) (collector.DecoderState, error) {
	return continuation, nil
}

func (s *session) Continuation() collector.DecoderState {
	return native.EncodeContinuation(continuation{
		Tools:      s.tools,
		SeedActive: s.seedActive,
		SeedLimit:  s.seedLimit,
	})
}

func (s *session) Session() *collector.CollectedSession { return s.session }

func (s *session) Unsupported() int { return s.unsupported + s.tools.LostCount() }

func (s *session) ApplyDeferredCredits([]collector.DeferredSegment) {}
