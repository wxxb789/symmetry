package codex

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

const (
	initialTurnKey   = "__initial__"
	maxMessageLedger = 512
)

// Collector returns the Codex transcript collector provider.
func Collector() collector.Provider { return Provider{} }

type Provider struct{}

func (Provider) Kind() string { return "codex" }

func (Provider) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return native.WalkSources(ctx, "codex", roots, func(path string, head []byte) native.Discovered {
		object, ok := native.DecodeObject(head)
		if !ok || native.FieldString(object, "type") != "session_meta" {
			return native.Discovered{}
		}
		payload := native.Nested(object, "payload")
		id := native.FirstNonEmpty(native.FieldString(payload, "id"), native.FieldString(payload, "session_id"), native.FallbackSessionID(path))
		return native.Discovered{
			NativeID:  id,
			CWD:       native.FieldString(payload, "cwd"),
			GitBranch: native.FieldString(native.Nested(payload, "git"), "branch"),
			OK:        id != "",
		}
	})
}

func (Provider) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	return collector.DecodeLines(ctx, ref, cursor, decoder{}, budget)
}

type decoder struct{}

func (decoder) Kind() string { return "codex" }

func (decoder) Open(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) (collector.DecoderSession, error) {
	return newSession(ref, cursor, rewritten), nil
}

// continuation persists ONLY bounded, opaque non-secret continuation state:
// hashed pending call keys + byte offsets, hashed session/turn markers, byte
// offset of the last turn_context model record, and bounded hashed mirror
// pairing state. Raw transcript text, file paths, branch names, or model names
// are NEVER persisted.
type continuation struct {
	Tools          *native.ToolLedger `json:"t,omitempty"`
	OwnSessionKey  string             `json:"os,omitempty"`
	Foreign        bool               `json:"f,omitempty"`
	ModelOffset    int64              `json:"mo,omitempty"`
	HasModelOffset bool               `json:"hm,omitempty"`
	TurnKey        string             `json:"tk,omitempty"`
	TurnSeq        int                `json:"ts,omitempty"`
	Messages       *messageState      `json:"m,omitempty"`
}

type mirrorCount struct {
	Canonical int `json:"c,omitempty"`
}

// messageState tracks canonical-before-event mirror pairing and same-turn
// published fallback credits. The deferred queue itself is engine-owned and is
// never duplicated here.
type messageState struct {
	Counts           map[string]mirrorCount `json:"v,omitempty"`
	Order            []string               `json:"o,omitempty"`
	PublishedTurnKey string                 `json:"ptk,omitempty"`
	PublishedEvents  map[string]int         `json:"pe,omitempty"`
}

func normalizeTurnKey(turnKey string) string {
	if turnKey == "" {
		return initialTurnKey
	}
	return turnKey
}

func newMessageState(state *messageState) *messageState {
	if state == nil {
		return &messageState{
			Counts:          make(map[string]mirrorCount, 16),
			PublishedEvents: make(map[string]int, 16),
		}
	}
	if state.Counts == nil {
		state.Counts = make(map[string]mirrorCount, 16)
	}
	if state.PublishedEvents == nil {
		state.PublishedEvents = make(map[string]int, 16)
	}
	return state
}

func (s *messageState) addCanonical(key string) {
	if key == "" {
		return
	}
	if _, ok := s.Counts[key]; !ok {
		s.Order = append(s.Order, key)
	}
	count := s.Counts[key]
	count.Canonical++
	s.Counts[key] = count
	for len(s.Order) > maxMessageLedger {
		oldest := s.Order[0]
		s.Order = s.Order[1:]
		delete(s.Counts, oldest)
	}
}

func (s *messageState) consumeCanonical(key string) bool {
	count := s.Counts[key]
	if count.Canonical <= 0 {
		return false
	}
	count.Canonical--
	s.Counts[key] = count
	return true
}

func (s *messageState) addPublishedEvent(turnKey, key string) {
	if key == "" {
		return
	}
	turnKey = normalizeTurnKey(turnKey)
	if s.PublishedTurnKey != turnKey {
		clear(s.PublishedEvents)
		s.PublishedTurnKey = turnKey
	}
	s.PublishedEvents[key]++
}

func (s *messageState) consumePublishedEvent(turnKey, key string) bool {
	turnKey = normalizeTurnKey(turnKey)
	if s.PublishedTurnKey == turnKey && s.PublishedEvents[key] > 0 {
		s.PublishedEvents[key]--
		if s.PublishedEvents[key] == 0 {
			delete(s.PublishedEvents, key)
		}
		return true
	}
	return false
}

func (s *messageState) publishedCount(turnKey string) int {
	turnKey = normalizeTurnKey(turnKey)
	total := 0
	if s.PublishedTurnKey == turnKey {
		for _, count := range s.PublishedEvents {
			if count > 0 {
				total += count
			}
		}
	}
	return total
}

func (s *messageState) resetTurn(newTurnKey string) {
	newTurnKey = normalizeTurnKey(newTurnKey)
	if s.PublishedTurnKey != "" && s.PublishedTurnKey != newTurnKey {
		clear(s.PublishedEvents)
		s.PublishedTurnKey = ""
	}
}

func mirrorKey(turnKey, role, text string) string {
	return native.OpaqueKey("codex_msg", normalizeTurnKey(turnKey)+"\x00"+role+"\x00"+strings.TrimSpace(text))
}

type session struct {
	ref            collector.SourceRef
	cursor         collector.SourceCursor
	session        *collector.CollectedSession
	tools          *native.ToolLedger
	messages       *messageState
	ownSessionKey  string
	foreign        bool
	modelOffset    int64
	hasModelOffset bool
	model          string
	modelCache     map[int64]string
	turnKey        string
	turnSeq        int
	lastTime       time.Time
	lostDeferred   int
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
		ref:            ref,
		cursor:         cursor,
		session:        native.NewCollectedSession("codex", ref),
		tools:          native.NewToolLedger(saved.Tools),
		messages:       newMessageState(saved.Messages),
		ownSessionKey:  saved.OwnSessionKey,
		foreign:        saved.Foreign,
		modelOffset:    saved.ModelOffset,
		hasModelOffset: saved.HasModelOffset,
		turnKey:        normalizeTurnKey(saved.TurnKey),
		turnSeq:        saved.TurnSeq,
		modelCache:     make(map[int64]string, 4),
	}
	if cursor.Session != nil {
		copied := *cursor.Session
		s.session = &copied
	}
	s.lastTime = s.session.StartedAt
	if s.hasModelOffset {
		s.model = reconstructModel(ref.Path, s.modelOffset, cursor.FileID, s.modelCache)
	}
	return s
}

func (s *session) Decode(record collector.Record, ctx collector.DecodeRecordContext) (collector.DecodeStep, error) {
	step := collector.DecodeStep{}
	object, ok := native.DecodeObject(record.Line)
	if !ok {
		step.State = s.Continuation()
		return step, nil
	}
	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = s.lastTime
	} else {
		s.lastTime = occurredAt
	}

	switch native.FieldString(object, "type") {
	case "session_meta":
		payload := native.Nested(object, "payload")
		if headerTime := native.TimestampFromAny(native.FieldRaw(payload, "timestamp")); !headerTime.IsZero() && s.session.StartedAt.IsZero() && s.cursor.Session == nil {
			s.session.StartedAt = headerTime
		} else if s.session.StartedAt.IsZero() && s.cursor.Session == nil && !occurredAt.IsZero() {
			s.session.StartedAt = occurredAt
		}
		if id := native.FieldString(payload, "id"); id != "" {
			key := native.OpaqueKey("session", id)
			if s.ownSessionKey == "" {
				s.ownSessionKey = key
			}
			s.foreign = s.ownSessionKey != key
		}
		if git := native.Nested(payload, "git"); git != nil {
			if branch := native.FieldString(git, "branch"); branch != "" {
				s.session.GitBranch = branch
			}
		}
	case "turn_context":
		payload := native.Nested(object, "payload")
		if value := native.FieldString(payload, "model"); value != "" {
			s.model = value
			s.modelOffset = record.Offset
			s.hasModelOffset = true
			s.modelCache[record.Offset] = value
		}
		nextTurnKey := s.turnKey
		nextTurnSeq := s.turnSeq
		if tid := native.FirstNonEmpty(native.FieldString(payload, "turn_id"), native.FieldString(payload, "id")); tid != "" {
			nextTurnKey = native.OpaqueKey("turn", tid)
		} else {
			nextTurnSeq++
			nextTurnKey = native.OpaqueKey("turnseq", native.Itoa(nextTurnSeq))
		}
		s.transitionTurn(&step, nextTurnKey, nextTurnSeq)
	case "compacted", "compaction":
		payload := native.Nested(object, "payload")
		content := native.FirstNonEmpty(native.FieldString(payload, "message"), native.FieldString(payload, "summary"))
		step.Drafts = append(step.Drafts, collector.TurnDraft{
			NativeEntryID:  native.FieldString(payload, "id"),
			Role:           collector.RoleCompaction,
			Content:        content,
			NativeSeedHint: s.foreign,
			OccurredAt:     occurredAt,
		})
	case "response_item":
		s.decodeResponseItem(object, record, occurredAt, ctx, &step)
	case "event_msg":
		s.decodeEventMessage(object, record, occurredAt, ctx, &step)
	}

	step.State = s.Continuation()
	if len(step.Drafts) > 0 {
		step.Session = cloneSession(s.session)
	}
	return step, nil
}

// transitionTurn defers a native turn transition until the engine has drained
// every deferred segment of the previous turn. A transient flush failure then
// leaves the previous turn identity intact for an exact retry.
func (s *session) transitionTurn(step *collector.DecodeStep, nextTurnKey string, nextTurnSeq int) {
	step.Flush = &collector.FlushRequest{Group: nextTurnKey}
	step.ResumeAfterFlush = func() {
		s.turnKey = nextTurnKey
		s.turnSeq = nextTurnSeq
		s.messages.resetTurn(nextTurnKey)
	}
}

func (s *session) decodeResponseItem(object native.JSONObject, record collector.Record, occurredAt time.Time, ctx collector.DecodeRecordContext, step *collector.DecodeStep) {
	payload := native.Nested(object, "payload")
	if payload == nil {
		return
	}
	entryID := native.FieldString(payload, "id")
	switch native.FieldString(payload, "type") {
	case "message":
		role := native.FieldString(payload, "role")
		if role != "user" && role != "assistant" {
			return
		}
		text := native.ContentText(native.FieldRaw(payload, "content"))
		if strings.TrimSpace(text) == "" {
			return
		}
		pairKey := mirrorKey(s.turnKey, role, text)
		if s.messages.consumePublishedEvent(s.turnKey, pairKey) {
			return
		}
		if deferredHas(ctx, pairKey) {
			step.Cancel = append(step.Cancel, pairKey)
		} else {
			s.messages.addCanonical(pairKey)
		}
		resolved, ok := native.RoleOf(role)
		if !ok {
			return
		}
		step.Drafts = append(step.Drafts, collector.TurnDraft{
			NativeEntryID:  entryID,
			Role:           resolved,
			Model:          s.model,
			Content:        text,
			NativeSeedHint: s.foreign,
			OccurredAt:     occurredAt,
		})

	case "function_call", "custom_tool_call", "local_shell_call":
		payloadType := native.FieldString(payload, "type")
		name := native.FieldString(payload, "name")
		callID := native.FirstNonEmpty(native.FieldString(payload, "call_id"), entryID)
		callInfo, structured, contentStr := parseToolCall(payloadType, name, payload)
		s.tools.Record(callID, record, callInfo)
		step.Drafts = append(step.Drafts, collector.TurnDraft{
			NativeEntryID:     callID,
			Role:              collector.RoleToolCall,
			Model:             s.model,
			ToolName:          callInfo.Name,
			ToolClass:         callInfo.Class,
			Content:           contentStr,
			StructuredPayload: structured,
			FilesTouched:      native.TargetPaths(callInfo.Targets),
			ToolTargets:       callInfo.Targets,
			TargetOverflow:    callInfo.Overflow,
			NativeSeedHint:    s.foreign,
			OccurredAt:        occurredAt,
		})

	case "function_call_output", "custom_tool_call_output":
		callID := native.FieldString(payload, "call_id")
		info, resolved := s.tools.Resolve(callID, true, s.ref.Path, s.cursor.FileID, reconstructCall)
		class := collector.ToolClassOther
		if resolved {
			class = info.Class
		}
		content, structuredOut := native.DecodeStructuredOrText(native.FieldRaw(payload, "output"))
		step.Drafts = append(step.Drafts, collector.TurnDraft{
			NativeEntryID:     resultEntryID(entryID, callID),
			ParentEntryID:     callID,
			Role:              collector.RoleToolResult,
			ToolName:          info.Name,
			ToolClass:         class,
			Content:           content,
			StructuredPayload: structuredOut,
			FilesTouched:      native.TargetPaths(info.Targets),
			ToolTargets:       info.Targets,
			TargetOverflow:    info.Overflow,
			NativeSeedHint:    s.foreign,
			OccurredAt:        occurredAt,
		})
	}
}

func (s *session) decodeEventMessage(object native.JSONObject, record collector.Record, occurredAt time.Time, ctx collector.DecodeRecordContext, step *collector.DecodeStep) {
	payload := native.Nested(object, "payload")
	if payload == nil {
		return
	}
	switch native.FieldString(payload, "type") {
	case "task_started":
		if tid := native.FieldString(payload, "turn_id"); tid != "" {
			s.transitionTurn(step, native.OpaqueKey("turn", tid), s.turnSeq)
		}
	case "user_message", "agent_message":
		role := "user"
		if native.FieldString(payload, "type") == "agent_message" {
			role = "assistant"
		}
		text := native.FieldString(payload, "message")
		if strings.TrimSpace(text) == "" {
			text = native.ContentText(native.FieldRaw(payload, "content"))
		}
		if strings.TrimSpace(text) == "" {
			return
		}
		pairKey := mirrorKey(s.turnKey, role, text)
		if s.messages.consumeCanonical(pairKey) {
			return
		}
		if ctx.IsolatedOversized && deferredTotal(ctx) > 0 {
			// Settle ALL older pending events FIRST in strict FIFO order at the
			// pre-oversized boundary before consuming this isolated >64 MiB
			// fallback record, then leave the line for a later poll.
			step.Flush = &collector.FlushRequest{All: true}
			step.HoldAfterFlush = true
			return
		}
		resolved, ok := native.RoleOf(role)
		if !ok {
			return
		}
		if s.activeProofCount(ctx) >= maxMessageLedger {
			step.Drafts = append(step.Drafts, collector.TurnDraft{
				Role:           resolved,
				Model:          s.model,
				Content:        text,
				NativeSeedHint: s.foreign,
				OccurredAt:     occurredAt,
			})
			return
		}
		encoded, _ := json.Marshal(deferredPayload{
			ModelOffset: s.modelOffset,
			HasModel:    s.hasModelOffset,
			Foreign:     s.foreign,
		})
		step.Defer = append(step.Defer, collector.DeferredSegment{
			Key:     pairKey,
			Group:   s.turnKey,
			Payload: encoded,
		})
	}
}

func (s *session) activeProofCount(ctx collector.DecodeRecordContext) int {
	return deferredCount(ctx, s.turnKey) + s.messages.publishedCount(s.turnKey)
}

func (s *session) Finish(hasMore bool, ctx collector.DecodeRecordContext) (collector.DecodeStep, error) {
	step := collector.DecodeStep{State: s.Continuation()}
	if !hasMore {
		step.Flush = &collector.FlushRequest{All: true}
		return step, nil
	}
	if ctx.IsolatedOversized && deferredTotal(ctx) > 0 {
		// The isolated oversized line queued its own fallback; flush it at the
		// line's boundary instead of carrying it into the next poll.
		step.Flush = &collector.FlushRequest{All: true}
	}
	return step, nil
}

func (s *session) Materialize(segment collector.DeferredSegment, line []byte) (collector.Materialized, error) {
	var payload deferredPayload
	if len(segment.Payload) > 0 {
		if err := json.Unmarshal(segment.Payload, &payload); err != nil {
			return collector.Materialized{}, collector.ErrDeferredTerminal
		}
	}
	draft, status := reconstructFallback(line, payload, s.lastTime, s.ref.Path, s.cursor.FileID, s.modelCache)
	switch status {
	case reconTransient:
		return collector.Materialized{}, collector.ErrDeferredTransient
	case reconTerminal:
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	if normalizeTurnKey(s.turnKey) == normalizeTurnKey(segment.Group) {
		s.messages.addPublishedEvent(segment.Group, segment.Key)
	}
	return collector.Materialized{
		Draft:        draft,
		Continuation: s.Continuation(),
		Session:      cloneSession(s.session),
	}, nil
}

func (s *session) Reconcile(cont collector.DecoderState, emitted []collector.DeferredSegment) (collector.DecoderState, error) {
	if len(cont) == 0 || len(emitted) == 0 {
		return cont, nil
	}
	var decoded continuation
	if err := json.Unmarshal(cont, &decoded); err != nil || decoded.Messages == nil {
		return cont, nil
	}
	messages := newMessageState(decoded.Messages)
	for _, segment := range emitted {
		if normalizeTurnKey(decoded.TurnKey) != normalizeTurnKey(segment.Group) {
			continue
		}
		messages.addPublishedEvent(segment.Group, segment.Key)
	}
	decoded.Messages = messages
	return native.EncodeContinuation(decoded), nil
}

func (s *session) Continuation() collector.DecoderState {
	return native.EncodeContinuation(continuation{
		Tools:          s.tools,
		OwnSessionKey:  s.ownSessionKey,
		Foreign:        s.foreign,
		ModelOffset:    s.modelOffset,
		HasModelOffset: s.hasModelOffset,
		TurnKey:        s.turnKey,
		TurnSeq:        s.turnSeq,
		Messages:       s.messages,
	})
}

func (s *session) Session() *collector.CollectedSession { return s.session }

func (s *session) Unsupported() int { return s.tools.LostCount() + s.lostDeferred }

func cloneSession(session *collector.CollectedSession) *collector.CollectedSession {
	if session == nil {
		return nil
	}
	copied := *session
	return &copied
}

func deferredTotal(ctx collector.DecodeRecordContext) int {
	if ctx.Deferred == nil {
		return 0
	}
	return ctx.Deferred.Total()
}

func deferredCount(ctx collector.DecodeRecordContext, group string) int {
	if ctx.Deferred == nil {
		return 0
	}
	return ctx.Deferred.Count(group)
}

func deferredHas(ctx collector.DecodeRecordContext, key string) bool {
	return ctx.Deferred != nil && ctx.Deferred.Has(key)
}

// ApplyDeferredCredits records carried-over segments that a scan-start session
// emitted before this scan's ordinary drafts, so a matching canonical mirror in
// a later poll is suppressed exactly once.
func (s *session) ApplyDeferredCredits(segments []collector.DeferredSegment) {
	for _, segment := range segments {
		s.messages.addPublishedEvent(segment.Group, segment.Key)
	}
}
