package pi

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

var (
	fileTools  = native.SetOf("read", "write", "edit", "apply_patch", "list", "glob", "grep", "view", "create")
	writeTools = native.SetOf("write", "edit", "apply_patch", "create")
	shellTools = native.SetOf("bash", "shell", "exec", "run")
)

// Collector returns the transcript collector provider for one pi-family kind.
func Collector(kind string) collector.Provider {
	if kind == "" {
		kind = "pi"
	}
	return Provider{KindName: kind}
}

type Provider struct{ KindName string }

func (p Provider) Kind() string { return p.KindName }

func (p Provider) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return native.WalkSources(ctx, p.KindName, roots, func(path string, head []byte) native.Discovered {
		if !native.FamilyPathAllowed(p.KindName, path) {
			return native.Discovered{}
		}
		object, ok := native.DecodeObject(head)
		if !ok || native.FieldString(object, "type") != "session" {
			return native.Discovered{}
		}
		if object["createdAt"] != nil {
			return native.Discovered{}
		}
		if object["timestamp"] == nil && object["title"] == nil && object["parentSession"] == nil &&
			object["branchedFrom"] == nil {
			return native.Discovered{}
		}
		id := native.FirstNonEmpty(native.FieldString(object, "id"), native.FallbackSessionID(path))
		return native.Discovered{
			NativeID:       id,
			CWD:            native.FieldString(object, "cwd"),
			GitBranch:      native.FieldString(object, "gitBranch"),
			HarnessVersion: native.FieldString(object, "version"),
			OK:             id != "",
		}
	})
}

func (p Provider) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	return collector.DecodeLines(ctx, ref, cursor, decoder{kind: p.KindName}, budget)
}

type decoder struct{ kind string }

func (d decoder) Kind() string { return d.kind }

func (d decoder) Open(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) (collector.DecoderSession, error) {
	return newSession(d.kind, ref, cursor, rewritten), nil
}

// continuation persists only opaque call keys/offsets and the model_change byte
// offset (never raw model/tool/target strings).
type continuation struct {
	Tools          *native.ToolLedger `json:"t,omitempty"`
	ModelOffset    int64              `json:"mo,omitempty"`
	HasModelOffset bool               `json:"hm,omitempty"`
}

type session struct {
	kind           string
	ref            collector.SourceRef
	cursor         collector.SourceCursor
	session        *collector.CollectedSession
	tools          *native.ToolLedger
	modelOffset    int64
	hasModelOffset bool
	model          string
	lastTime       time.Time
}

func newSession(kind string, ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) *session {
	saved := continuation{}
	if rewritten {
		cursor.Continuation = nil
	} else {
		native.DecodeContinuation(cursor, &saved)
	}
	s := &session{
		kind:           kind,
		ref:            ref,
		cursor:         cursor,
		session:        native.NewCollectedSession(kind, ref),
		tools:          native.NewToolLedger(saved.Tools),
		modelOffset:    saved.ModelOffset,
		hasModelOffset: saved.HasModelOffset,
		lastTime:       time.Time{},
	}
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		s.lastTime = cursor.Session.StartedAt
	}
	if s.hasModelOffset {
		s.model = reconstructModel(ref.Path, s.modelOffset, cursor.FileID)
	}
	return s
}

func (s *session) Decode(record collector.Record, _ collector.DecodeRecordContext) (collector.DecodeStep, error) {
	drafts := make([]collector.TurnDraft, 0, 1)
	object, ok := native.DecodeObject(record.Line)
	if !ok {
		return collector.DecodeStep{State: s.Continuation()}, nil
	}
	entryType := native.FieldString(object, "type")
	message := native.Nested(object, "message")
	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "timestamp"))
	if occurredAt.IsZero() && message != nil {
		occurredAt = native.TimestampFromAny(native.FieldRaw(message, "timestamp"))
	}
	if occurredAt.IsZero() {
		occurredAt = s.lastTime
	} else {
		s.lastTime = occurredAt
	}
	if s.session.StartedAt.IsZero() && s.cursor.Session == nil && !occurredAt.IsZero() {
		s.session.StartedAt = occurredAt
	}
	entryID := native.FieldString(object, "id")
	parentID := native.FieldString(object, "parentId")

	switch entryType {
	case "session":
		if value := native.FieldString(object, "id"); value != "" {
			s.session.NativeSessionID = value
		}
		if value := native.FieldString(object, "title"); value != "" {
			s.session.Title = value
		}
		if value := native.FieldString(object, "version"); value != "" {
			s.session.HarnessVersion = value
		}
	case "title":
		if value := native.FieldString(object, "title"); value != "" {
			s.session.Title = value
		}
	case "session_info":
		if value := native.FieldString(object, "name"); value != "" {
			s.session.Title = value
		}
	case "model_change":
		if value := native.FieldString(object, "modelId"); value != "" {
			s.model = value
			s.modelOffset = record.Offset
			s.hasModelOffset = true
		}
	case "compaction":
		content := native.FieldString(object, "summary")
		if strings.TrimSpace(content) == "" {
			break
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID: entryID,
			ParentEntryID: parentID,
			Role:          collector.RoleCompaction,
			Content:       content,
			OccurredAt:    occurredAt,
		})
	case "message":
		if message == nil {
			break
		}
		drafts = s.appendMessage(drafts, record, message, entryID, parentID, occurredAt)
	}
	return collector.DecodeStep{Drafts: drafts, State: s.Continuation()}, nil
}

func (s *session) appendMessage(
	drafts []collector.TurnDraft,
	record collector.Record,
	message native.JSONObject,
	entryID, parentID string,
	occurredAt time.Time,
) []collector.TurnDraft {
	role := native.FieldString(message, "role")
	model := native.FieldString(message, "model")
	if model == "" {
		model = s.model
	}
	contentRaw := native.FieldRaw(message, "content")
	switch role {
	case "user":
		if text := native.ContentText(contentRaw); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          collector.RoleUser,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	case "assistant":
		blocks, ok := native.BlocksOf(contentRaw)
		if !ok {
			if text := native.ContentText(contentRaw); strings.TrimSpace(text) != "" {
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
			switch native.FieldString(block, "type") {
			case "text":
				if value := native.FieldString(block, "text"); value != "" {
					textParts = append(textParts, value)
				}
			case "toolCall", "tool_call":
				name := native.FieldString(block, "name")
				callID := native.FieldString(block, "id")
				if callID == "" {
					callID = entryID + ":tool:" + native.Itoa(index)
				}
				structured := native.NormalizeArguments(native.FieldRaw(block, "arguments"))
				if structured == nil {
					structured = native.NormalizeArguments(native.FieldRaw(block, "input"))
				}
				class := toolClass(name, block, structured)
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
		callID := native.FieldString(message, "toolCallId")
		if callID == "" {
			callID = native.FieldString(message, "tool_call_id")
		}
		info, resolved := s.tools.Resolve(callID, true, s.ref.Path, s.cursor.FileID, reconstructCall)
		class := collector.ToolClassOther
		if resolved {
			class = info.Class
		}
		var payload json.RawMessage
		if native.FieldBool(message, "isError") || native.FieldBool(message, "is_error") {
			payload = json.RawMessage(`{"is_error":true}`)
		}
		content, structuredOut := native.DecodeStructuredOrText(contentRaw)
		if len(structuredOut) > 0 && len(payload) == 0 {
			payload = structuredOut
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     resultEntryID(entryID, callID),
			ParentEntryID:     callID,
			Role:              collector.RoleToolResult,
			ToolName:          info.Name,
			ToolClass:         class,
			Content:           content,
			StructuredPayload: payload,
			FilesTouched:      native.TargetPaths(info.Targets),
			ToolTargets:       info.Targets,
			TargetOverflow:    info.Overflow,
			OccurredAt:        occurredAt,
		})
	}
	return drafts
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
		Tools:          s.tools,
		ModelOffset:    s.modelOffset,
		HasModelOffset: s.hasModelOffset,
	})
}

func (s *session) Session() *collector.CollectedSession { return s.session }

func (s *session) Unsupported() int { return s.tools.LostCount() }

func reconstructModel(path string, offset int64, expectedFileID string) string {
	if path == "" || offset < 0 {
		return ""
	}
	line, err := native.ReadRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := native.DecodeObject(line)
	if !ok || native.FieldString(object, "type") != "model_change" {
		return ""
	}
	return native.FieldString(object, "modelId")
}

func reconstructCall(line []byte, callID string) (native.ToolCallInfo, bool) {
	object, ok := native.DecodeObject(line)
	if !ok {
		return native.ToolCallInfo{}, false
	}
	entryID := native.FieldString(object, "id")
	blocks, ok := native.BlocksOf(native.FieldRaw(native.Nested(object, "message"), "content"))
	if !ok {
		return native.ToolCallInfo{}, false
	}
	for index, block := range blocks {
		btype := native.FieldString(block, "type")
		if btype != "toolCall" && btype != "tool_call" {
			continue
		}
		id := native.FieldString(block, "id")
		if id == "" {
			id = entryID + ":tool:" + native.Itoa(index)
		}
		if id != callID {
			continue
		}
		name := native.FieldString(block, "name")
		structured := native.NormalizeArguments(native.FieldRaw(block, "arguments"))
		if structured == nil {
			structured = native.NormalizeArguments(native.FieldRaw(block, "input"))
		}
		class := toolClass(name, block, structured)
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

func toolClass(name string, block native.JSONObject, structured json.RawMessage) collector.ToolClass {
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

func resultEntryID(entryID, callID string) string {
	if entryID != "" {
		return entryID
	}
	if callID == "" {
		return ""
	}
	return callID + ":result"
}

func (s *session) ApplyDeferredCredits([]collector.DeferredSegment) {}
