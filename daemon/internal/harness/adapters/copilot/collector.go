package copilot

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

const (
	collectorKind = "copilot"
	chunkGroup    = "copilot-chunk"
	maxModelBytes = 128
)

var (
	sessionDirPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

	fileToolNames = native.SetOf(
		"view", "read", "read_file", "write", "edit", "create", "apply_patch", "patch",
		"delete", "str_replace_editor", "notebook_edit", "list_dir", "glob", "grep", "find", "ls", "search",
	)
	writeToolNames = native.SetOf(
		"write", "edit", "create", "apply_patch", "patch", "delete", "str_replace_editor", "notebook_edit",
	)
	shellToolNames = native.SetOf("bash", "powershell", "shell", "local_shell", "run_command", "terminal", "cmd")
)

// Collector returns the Copilot transcript collector provider.
func Collector() collector.Provider { return Provider{} }

type Provider struct{}

func (Provider) Kind() string { return collectorKind }

// Discover accepts only `<session-state>/<uuid>/events.jsonl` whose persisted
// header establishes the session identity and working directory. A session
// directory with no events, a legacy flat `<uuid>.jsonl`, and a mismatched
// session id are all skipped rather than guessed.
func (Provider) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return native.WalkSources(ctx, collectorKind, roots, func(path string, head []byte) native.Discovered {
		if !strings.EqualFold(filepath.Base(path), "events.jsonl") {
			return native.Discovered{}
		}
		sessionID := filepath.Base(filepath.Dir(path))
		if !sessionDirPattern.MatchString(sessionID) {
			return native.Discovered{}
		}
		object, ok := native.DecodeObject(head)
		if !ok {
			return native.Discovered{}
		}
		eventType := native.FieldString(object, "type")
		if eventType != "session.start" && eventType != "session.resume" {
			return native.Discovered{}
		}
		data := native.Nested(object, "data")
		if eventType == "session.start" {
			if id := native.FieldString(data, "sessionId"); id != "" && !strings.EqualFold(id, sessionID) {
				return native.Discovered{}
			}
		}
		context := native.Nested(data, "context")
		cwd := native.FirstNonEmpty(native.FieldString(context, "cwd"), native.FieldString(context, "gitRoot"))
		if strings.TrimSpace(cwd) == "" {
			return native.Discovered{}
		}
		return native.Discovered{
			NativeID:       sessionID,
			CWD:            cwd,
			GitBranch:      native.FieldString(context, "branch"),
			HarnessVersion: native.FieldString(data, "copilotVersion"),
			OK:             true,
		}
	})
}

func (Provider) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	return collector.DecodeLines(ctx, ref, cursor, decoder{}, budget)
}

type decoder struct{}

func (decoder) Kind() string { return collectorKind }

func (decoder) Open(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) (collector.DecoderSession, error) {
	return newSession(ref, cursor, rewritten), nil
}

// continuation persists only opaque, plaintext-free state: the bounded
// outstanding tool-call ledger, the byte offset of the last model-bearing
// record, and an opaque hash of any pending chunk source. Raw model names,
// message ids, and transcript text are never persisted.
type continuation struct {
	Tools            *native.ToolLedger `json:"t,omitempty"`
	ModelOffset      int64              `json:"mo,omitempty"`
	HasModelOffset   bool               `json:"hm,omitempty"`
	PendingChunkHash string             `json:"pc,omitempty"`
}

type session struct {
	ref                     collector.SourceRef
	cursor                  collector.SourceCursor
	session                 *collector.CollectedSession
	tools                   *native.ToolLedger
	modelOffset             int64
	hasModelOffset          bool
	pendingChunkMessageHash string
	model                   string
	lastTime                time.Time
	unsupported             int
}

func newSession(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) *session {
	saved := continuation{}
	if rewritten {
		cursor.Continuation = nil
		cursor.Session = nil
	} else {
		native.DecodeContinuation(cursor, &saved)
	}
	s := &session{
		ref:                     ref,
		cursor:                  cursor,
		session:                 native.NewCollectedSession(collectorKind, ref),
		tools:                   native.NewToolLedger(saved.Tools),
		modelOffset:             saved.ModelOffset,
		hasModelOffset:          saved.HasModelOffset,
		pendingChunkMessageHash: saved.PendingChunkHash,
	}
	if cursor.Session != nil {
		copied := *cursor.Session
		s.session = &copied
	}
	s.lastTime = s.session.StartedAt
	if s.hasModelOffset {
		s.model = reconstructModel(ref.Path, s.modelOffset, cursor.FileID)
	}
	return s
}

func (s *session) recordModel(model string, record collector.Record) {
	model = boundedModel(model)
	if model == "" {
		return
	}
	s.model = model
	s.modelOffset = record.Offset
	s.hasModelOffset = true
}

func (s *session) Decode(record collector.Record, ctx collector.DecodeRecordContext) (collector.DecodeStep, error) {
	step := collector.DecodeStep{}
	object, ok := native.DecodeObject(record.Line)
	if !ok {
		step.State = s.Continuation()
		step.Session = cloneSession(s.session)
		return step, nil
	}
	// A deferred partial assistant response must materialize before any later
	// turn-bearing record. Without this pre-record boundary, a chunk followed
	// by a prompt, tool event, compaction, or another message would emit that
	// record first and leave the chunk to the end-of-scan flush. HoldAfterFlush
	// rewinds to this record so it is decoded again with the queue drained.
	if ctx.Deferred == nil || ctx.Deferred.Total() == 0 {
		s.pendingChunkMessageHash = ""
	} else if chunkBoundaryRecord(object) && !continuesDeferredChunk(object, s.pendingChunkMessageHash, ctx.IsolatedOversized) {
		s.pendingChunkMessageHash = ""
		return collector.DecodeStep{
			State:          s.Continuation(),
			Session:        cloneSession(s.session),
			Flush:          &collector.FlushRequest{All: true},
			HoldAfterFlush: true,
		}, nil
	}
	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = s.lastTime
	} else {
		s.lastTime = occurredAt
	}
	s.decode(object, record, occurredAt, ctx, &step)
	step.State = s.Continuation()
	// Session metadata is projected on every record so a zero-turn first scan
	// still persists the authoritative identity and start time before turns
	// materialize in a later poll.
	step.Session = cloneSession(s.session)
	return step, nil
}

// chunkBoundaryRecord reports record types that must follow a deferred
// assistant chunk: turn-bearing records plus model changes, which would
// otherwise retroactively change the deferred chunk's fallback model. A chunk
// for another message is also a boundary, so every assistant.message drains
// the pre-record queue; this avoids relying on an engine-owned queue payload to
// identify the pending message.
func chunkBoundaryRecord(object native.JSONObject) bool {
	switch native.FieldString(object, "type") {
	case "user.message", "assistant.message", "tool.execution_start", "tool.execution_complete", "session.compaction_complete", "session.model_change":
		return true
	default:
		return false
	}
}

// continuesDeferredChunk reports whether this record is another partial chunk
// of the response already deferred, rather than an interruption or a new
// assistant message. Such a chunk may join the queue without a pre-record
// flush; every other turn-bearing record drains the queue first.
func continuesDeferredChunk(object native.JSONObject, pendingMessageHash string, isolated bool) bool {
	if pendingMessageHash == "" || native.FieldString(object, "type") != "assistant.message" {
		return false
	}
	data := native.Nested(object, "data")
	if data == nil {
		return false
	}
	messageID := native.FieldString(data, "messageId")
	if messageID == "" || native.OpaqueKey("copilot-message", strings.ToLower(messageID)) != pendingMessageHash {
		return false
	}
	chunkCount := int(native.FieldInt(data, "chunkCount"))
	chunkIndex := int(native.FieldInt(data, "chunkIndex"))
	if data["chunkIndex"] == nil || chunkCount <= 1 || chunkIndex < 0 || chunkIndex >= chunkCount-1 {
		return false
	}
	if strings.TrimSpace(native.FieldString(data, "content")) == "" || isolated {
		return false
	}
	requests, _ := native.BlocksOf(native.FieldRaw(data, "toolRequests"))
	return len(requests) == 0 && native.FieldString(object, "agentId") == ""
}

func (s *session) decode(object native.JSONObject, record collector.Record, occurredAt time.Time, ctx collector.DecodeRecordContext, step *collector.DecodeStep) {
	data := native.Nested(object, "data")
	if data == nil {
		return
	}
	switch native.FieldString(object, "type") {
	case "session.start":
		s.decodeStart(record, data)
	case "session.resume":
		if context := native.Nested(data, "context"); context != nil {
			if branch := native.FieldString(context, "branch"); branch != "" {
				s.session.GitBranch = branch
			}
		}
		s.recordModel(native.FieldString(data, "selectedModel"), record)
	case "session.context_changed":
		if branch := native.FieldString(data, "branch"); branch != "" {
			s.session.GitBranch = branch
		}
	case "session.model_change":
		s.recordModel(native.FieldString(data, "newModel"), record)
	case "user.message":
		s.decodeUserMessage(object, data, occurredAt, step)
	case "assistant.message":
		s.decodeAssistantMessage(record, object, data, occurredAt, ctx, step)
	case "tool.execution_start":
		s.decodeToolStart(record, data, occurredAt, step)
	case "tool.execution_complete":
		s.decodeToolComplete(record, object, data, occurredAt, step)
	case "session.compaction_complete":
		if !native.FieldBool(data, "success") {
			return
		}
		content := native.FieldString(data, "summaryContent")
		if strings.TrimSpace(content) == "" {
			return
		}
		step.Drafts = append(step.Drafts, collector.TurnDraft{
			NativeEntryID: native.FieldString(object, "id"),
			Role:          collector.RoleCompaction,
			Content:       content,
			OccurredAt:    occurredAt,
		})
	}
}

func (s *session) decodeStart(record collector.Record, data native.JSONObject) {
	if id := native.FieldString(data, "sessionId"); id != "" {
		s.session.NativeSessionID = id
	}
	if version := native.FieldString(data, "copilotVersion"); version != "" {
		s.session.HarnessVersion = version
	}
	if context := native.Nested(data, "context"); context != nil {
		if branch := native.FieldString(context, "branch"); branch != "" {
			s.session.GitBranch = branch
		}
	}
	if started := native.TimestampFromAny(native.FieldRaw(data, "startTime")); !started.IsZero() {
		if s.session.StartedAt.IsZero() {
			s.session.StartedAt = started
		}
		if s.lastTime.IsZero() {
			s.lastTime = started
		}
	}
	s.recordModel(native.FieldString(data, "selectedModel"), record)
}

func (s *session) decodeUserMessage(object, data native.JSONObject, occurredAt time.Time, step *collector.DecodeStep) {
	content := native.FieldString(data, "content")
	if strings.TrimSpace(content) == "" {
		s.unsupported++
		return
	}
	step.Drafts = append(step.Drafts, collector.TurnDraft{
		NativeEntryID:     native.FirstNonEmpty(native.FieldString(data, "messageId"), native.FieldString(object, "id")),
		Role:              collector.RoleUser,
		Content:           content,
		StructuredPayload: syntheticUserPayload(object, data),
		OccurredAt:        occurredAt,
	})
}

func (s *session) decodeAssistantMessage(record collector.Record, object, data native.JSONObject, occurredAt time.Time, ctx collector.DecodeRecordContext, step *collector.DecodeStep) {
	messageID := native.FieldString(data, "messageId")
	if messageID == "" {
		s.unsupported++
		return
	}
	parentID := native.FieldString(data, "originatingMessageId")
	chunkCount := int(native.FieldInt(data, "chunkCount"))
	chunkIndex := int(native.FieldInt(data, "chunkIndex"))
	hasChunkIndex := data["chunkIndex"] != nil
	agentID := native.FieldString(object, "agentId")
	if hasChunkIndex && chunkIndex < 0 {
		s.unsupported++
		return
	}

	rawRequests := native.FieldRaw(data, "toolRequests")
	requests, requestsOK := native.BlocksOf(rawRequests)
	content := native.FieldString(data, "content")
	s.recordModel(native.FieldString(data, "model"), record)
	model := s.model
	if len(rawRequests) > 0 && string(rawRequests) != "null" && !requestsOK {
		s.unsupported++
	}
	if strings.TrimSpace(content) != "" {
		entryIndex := chunkIndex
		if !hasChunkIndex {
			entryIndex = -1
		}
		draft := collector.TurnDraft{
			NativeEntryID:     copilotAssistantEntryID(messageID, entryIndex, chunkCount),
			ParentEntryID:     parentID,
			Role:              collector.RoleAssistant,
			Model:             model,
			Content:           content,
			StructuredPayload: chunkPayloadMetadata(entryIndex, chunkCount),
			OccurredAt:        occurredAt,
		}
		if chunkCount > 1 && hasChunkIndex && chunkIndex >= 0 && len(requests) == 0 && agentID == "" && !ctx.IsolatedOversized && chunkIndex < chunkCount-1 {
			payload, _ := json.Marshal(chunkPayload{
				Index: chunkIndex,
				Count: chunkCount,
				Hash:  native.OpaqueKey("copilot-message", strings.ToLower(messageID)),
			})
			step.Defer = append(step.Defer, collector.DeferredSegment{
				Key:     native.OpaqueKey("copilot-chunk", messageID+":"+strconv.Itoa(chunkIndex)),
				Group:   chunkGroup,
				Payload: payload,
			})
			s.pendingChunkMessageHash = native.OpaqueKey("copilot-message", strings.ToLower(messageID))
		} else {
			step.Drafts = append(step.Drafts, draft)
		}
	}

	for _, request := range requests {
		callID := native.FieldString(request, "toolCallId")
		name := native.FieldString(request, "name")
		if callID == "" || name == "" {
			s.unsupported++
			continue
		}
		s.appendToolCallDraft(record, callID, messageID, model, name, request, occurredAt, step)
	}
}

func (s *session) decodeToolStart(record collector.Record, data native.JSONObject, occurredAt time.Time, step *collector.DecodeStep) {
	callID := native.FieldString(data, "toolCallId")
	name := native.FieldString(data, "toolName")
	if callID == "" || name == "" {
		s.unsupported++
		return
	}
	if s.tools.Has(callID) {
		return
	}
	model := native.FirstNonEmpty(native.FieldString(data, "model"), s.model)
	s.appendToolCallDraft(record, callID, "", model, name, data, occurredAt, step)
}

func (s *session) appendToolCallDraft(
	record collector.Record,
	callID, parentID, model, name string,
	fields native.JSONObject,
	occurredAt time.Time,
	step *collector.DecodeStep,
) {
	structured := native.NormalizeArguments(native.FieldRaw(fields, "arguments"))
	mcp := native.FieldString(fields, "mcpServerName") != "" || native.FieldString(fields, "mcpToolName") != ""
	info := copilotCallInfo(name, mcp, structured)
	s.tools.Record(callID, record, info)
	step.Drafts = append(step.Drafts, collector.TurnDraft{
		NativeEntryID:     callID,
		ParentEntryID:     parentID,
		Role:              collector.RoleToolCall,
		Model:             model,
		ToolName:          info.Name,
		ToolClass:         info.Class,
		StructuredPayload: structured,
		FilesTouched:      native.TargetPaths(info.Targets),
		ToolTargets:       info.Targets,
		TargetOverflow:    info.Overflow,
		OccurredAt:        occurredAt,
	})
}

func (s *session) decodeToolComplete(record collector.Record, object, data native.JSONObject, occurredAt time.Time, step *collector.DecodeStep) {
	callID := native.FieldString(data, "toolCallId")
	if callID == "" {
		s.unsupported++
		return
	}
	info, resolved := s.tools.Resolve(callID, true, s.ref.Path, s.cursor.FileID, s.reconstructCall)
	class := collector.ToolClassOther
	name := ""
	var targets []collector.ToolTarget
	overflow := false
	if resolved {
		class = info.Class
		name = info.Name
		targets = info.Targets
		overflow = info.Overflow
	}
	success := native.FieldBool(data, "success")
	content, structured := copilotToolResult(native.FieldRaw(data, "result"))
	errorObject := native.Nested(data, "error")
	errorMessage := native.FieldString(errorObject, "message")
	errorCode := native.FieldString(errorObject, "code")
	if !success {
		content = native.FirstNonEmpty(content, errorMessage)
	} else if content == "" && len(structured) == 0 {
		structured = json.RawMessage(`{"ok":true}`)
	}
	if !success {
		meta := map[string]any{"is_error": true}
		if errorCode != "" {
			meta["error_code"] = errorCode
		}
		if len(structured) > 0 {
			meta["structured"] = structured
		}
		encoded, err := json.Marshal(meta)
		if err == nil {
			structured = encoded
		} else {
			structured = json.RawMessage(`{"is_error":true}`)
		}
	}
	entryID := native.FieldString(object, "id")
	if entryID == "" {
		entryID = callID + ":result"
	} else {
		entryID += ":" + callID
	}
	step.Drafts = append(step.Drafts, collector.TurnDraft{
		NativeEntryID:     entryID,
		ParentEntryID:     callID,
		Role:              collector.RoleToolResult,
		ToolName:          name,
		ToolClass:         class,
		Content:           content,
		StructuredPayload: structured,
		FilesTouched:      native.TargetPaths(targets),
		ToolTargets:       targets,
		TargetOverflow:    overflow,
		OccurredAt:        occurredAt,
	})
}

// reconstructCall rebuilds one tool-call classification from the exact native
// record selected by the ledger.
func (s *session) reconstructCall(line []byte, callID string) (native.ToolCallInfo, bool) {
	object, ok := native.DecodeObject(line)
	if !ok {
		return native.ToolCallInfo{}, false
	}
	data := native.Nested(object, "data")
	if data == nil {
		return native.ToolCallInfo{}, false
	}
	switch native.FieldString(object, "type") {
	case "tool.execution_start":
		if native.FieldString(data, "toolCallId") != callID {
			return native.ToolCallInfo{}, false
		}
		name := native.FieldString(data, "toolName")
		structured := native.NormalizeArguments(native.FieldRaw(data, "arguments"))
		mcp := native.FieldString(data, "mcpServerName") != "" || native.FieldString(data, "mcpToolName") != ""
		return copilotCallInfo(name, mcp, structured), true
	case "assistant.message":
		requests, _ := native.BlocksOf(native.FieldRaw(data, "toolRequests"))
		for _, request := range requests {
			if native.FieldString(request, "toolCallId") != callID {
				continue
			}
			name := native.FieldString(request, "name")
			structured := native.NormalizeArguments(native.FieldRaw(request, "arguments"))
			mcp := native.FieldString(request, "mcpServerName") != "" || native.FieldString(request, "mcpToolName") != ""
			return copilotCallInfo(name, mcp, structured), true
		}
	}
	return native.ToolCallInfo{}, false
}

func copilotCallInfo(name string, mcp bool, structured json.RawMessage) native.ToolCallInfo {
	class := copilotToolClass(name, mcp, structured)
	extracted := native.ExtractToolTargets(name, structured, class == collector.ToolClassFile && native.NameIn(name, writeToolNames))
	return native.ToolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}
}

func copilotToolClass(name string, mcp bool, structured json.RawMessage) collector.ToolClass {
	if mcp || native.IsMCPToolName(name) {
		return collector.ToolClassMCP
	}
	switch {
	case native.NameIn(name, shellToolNames), native.HasCommandArgument(structured):
		return collector.ToolClassShell
	case native.NameIn(name, fileToolNames):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

// copilotToolResult extracts the display text and structured payload from
// Copilot's persisted tool result. Detailed text wins because it preserves
// diffs and complete command output for the archive.
func copilotToolResult(raw json.RawMessage) (string, json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	object, ok := native.DecodeObject(raw)
	if !ok {
		return "", nil
	}
	content := native.FirstNonEmpty(
		native.FieldString(object, "detailedContent"),
		native.FieldString(object, "content"),
		native.FieldString(object, "text_result_for_llm"),
	)
	structured := native.NormalizeArguments(native.FieldRaw(object, "structuredContent"))
	if content == "" {
		content = native.ContentText(native.FieldRaw(object, "contents"))
	}
	return content, structured
}

func syntheticUserPayload(object, data native.JSONObject) json.RawMessage {
	fields := map[string]any{}
	if value := native.FieldString(data, "delivery"); value != "" && value != "idle" {
		fields["delivery"] = value
	}
	if value := native.FieldString(data, "source"); value != "" && value != "user" {
		fields["source"] = value
	}
	if value := native.FieldString(object, "agentId"); value != "" {
		fields["agent_id"] = value
	}
	if native.FieldBool(data, "isAutopilotContinuation") {
		fields["autopilot_continuation"] = true
	}
	if native.FieldBool(data, "agentAuthored") {
		fields["agent_authored"] = true
	}
	if len(fields) == 0 {
		return nil
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return encoded
}

func copilotAssistantEntryID(messageID string, chunkIndex, chunkCount int) string {
	if chunkCount > 1 && chunkIndex >= 0 {
		return messageID + "#" + strconv.Itoa(chunkIndex)
	}
	return messageID
}

func chunkPayloadMetadata(chunkIndex, chunkCount int) json.RawMessage {
	if chunkCount <= 1 || chunkIndex < 0 {
		return nil
	}
	encoded, err := json.Marshal(map[string]int{"chunk_index": chunkIndex, "chunk_count": chunkCount})
	if err != nil {
		return nil
	}
	return encoded
}

func boundedModel(model string) string {
	model = strings.TrimSpace(model)
	if len(model) > maxModelBytes {
		return model[:maxModelBytes]
	}
	return model
}

func cloneSession(session *collector.CollectedSession) *collector.CollectedSession {
	if session == nil {
		return nil
	}
	copied := *session
	return &copied
}

func (s *session) Continuation() collector.DecoderState {
	return native.EncodeContinuation(continuation{
		Tools:            s.tools,
		ModelOffset:      s.modelOffset,
		HasModelOffset:   s.hasModelOffset,
		PendingChunkHash: s.pendingChunkMessageHash,
	})
}

func (s *session) Session() *collector.CollectedSession { return s.session }

func (s *session) Unsupported() int { return s.unsupported + s.tools.LostCount() }

func reconstructModel(path string, offset int64, expectedFileID string) string {
	if path == "" || offset < 0 {
		return ""
	}
	line, err := native.ReadRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := native.DecodeObject(line)
	if !ok {
		return ""
	}
	data := native.Nested(object, "data")
	if data == nil {
		return ""
	}
	switch native.FieldString(object, "type") {
	case "session.start", "session.resume":
		return boundedModel(native.FieldString(data, "selectedModel"))
	case "session.model_change":
		return boundedModel(native.FieldString(data, "newModel"))
	case "assistant.message":
		return boundedModel(native.FieldString(data, "model"))
	default:
		return ""
	}
}
