package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	codexFileTools = setOf("apply_patch", "read_file", "write_file", "edit_file", "list_dir",
		"grep_files", "view_image", "create_file", "view")
	codexWriteTools = setOf("apply_patch", "write_file", "edit_file", "create_file")
	codexShellTools = setOf("shell", "exec_command", "shell_command", "local_shell", "container.exec",
		"shell_interact", "write_stdin")
)

type Codex struct{}

func (Codex) Kind() string { return "codex" }

func (Codex) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "codex", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok || fieldString(object, "type") != "session_meta" {
			return discovered{}
		}
		payload := nested(object, "payload")
		id := firstNonEmpty(fieldString(payload, "id"), fieldString(payload, "session_id"), fallbackSessionID(path))
		return discovered{
			NativeID:  id,
			CWD:       fieldString(payload, "cwd"),
			GitBranch: fieldString(nested(payload, "git"), "branch"),
			OK:        id != "",
		}
	})
}

func (Codex) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	if scan.Rewritten {
		cursor.Continuation = nil
		cursor.LastTurnSeq = 0
	}
	output := decodeCodexWithMore(scan.Records, ref, cursor, scan.More)
	delta := collector.DeltaFromScan(scan, output.Turns)
	if output.Session != nil {
		delta.FallbackTime = output.Session.StartedAt
		delta.Session = output.Session
	}
	delta.Unsupported = output.Unsupported
	delta.Continuation = encodeContinuation(output.Continuation)
	return delta, nil
}

// codexContinuation persists ONLY bounded, opaque non-secret continuation
// state: hashed pending call keys + offsets, hashed own-session/turn markers,
// and byte offset of the last turn_context model record. Raw model names, tool
// names, targets, or message text are never persisted in continuation state.
type codexContinuation struct {
	Tools          *toolLedger    `json:"t,omitempty"`
	OwnSessionKey  string         `json:"os,omitempty"`
	Foreign        bool           `json:"f,omitempty"`
	ModelOffset    int64          `json:"mo,omitempty"`
	HasModelOffset bool           `json:"hm,omitempty"`
	TurnKey        string         `json:"tk,omitempty"`
	TurnSeq        int            `json:"ts,omitempty"`
	Messages       *messageLedger `json:"m,omitempty"`
}

// pendingFallbackEvent holds an unpaired event_msg in the single unified
// pairing queue (covering both same-page and cross-page pairings). It stores
// ONLY opaque byte offset and SHA-256 fingerprint (never raw text) until
// either a matching canonical response_item consumes it one-to-one (keeping
// the canonical NativeEntryID) or a turn/EOF boundary flushes it.
type pendingFallbackEvent struct {
	Key          string `json:"k"`
	Offset       int64  `json:"o"`
	EndOffset    int64  `json:"eo,omitempty"`
	PrefixSHA256 string `json:"p,omitempty"`
	TailSHA256   string `json:"t,omitempty"`
	RecordSHA256 string `json:"h"`
	TurnKey      string `json:"tk,omitempty"`
	ModelOffset  int64  `json:"mo,omitempty"`
	HasModel     bool   `json:"hm,omitempty"`
	Foreign      bool   `json:"f,omitempty"`
}

// messageCounter tracks unpaired counts per opaque (turnScope, role,
// contentHash) key:
//   - Canonical: emitted canonical response_items awaiting an event_msg mirror
//     (each cancels at most one event_msg one-to-one).
//   - Event: fallback event_msgs already published at a prior EOF/poll boundary
//     (each suppresses at most one later matching canonical response_item
//     one-to-one so one native message never publishes two duplicate turns).
type messageCounter struct {
	Canonical int `json:"c,omitempty"`
	Event     int `json:"e,omitempty"`
}

type messageLedger struct {
	Values       map[string]messageCounter `json:"v,omitempty"`
	Order        []string                  `json:"o,omitempty"`
	PendingQueue []pendingFallbackEvent    `json:"pf,omitempty"`
}

func newMessageLedger(ledger *messageLedger) *messageLedger {
	if ledger == nil {
		return &messageLedger{Values: make(map[string]messageCounter, 16)}
	}
	if ledger.Values == nil {
		ledger.Values = make(map[string]messageCounter, 16)
	}
	return ledger
}

func (l *messageLedger) touch(key string) {
	if _, exists := l.Values[key]; !exists {
		l.Order = append(l.Order, key)
	}
}

func (l *messageLedger) trim() {
	for len(l.Order) > maxMessageLedger {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Values, oldest)
	}
}

// consumePending removes the earliest queued fallback event matching key
// (one-to-one across both current-page and cross-page entries) and returns
// it so callers can clean up any matching in-memory draft cache.
func (l *messageLedger) consumePending(key string) (pendingFallbackEvent, bool) {
	if l == nil || key == "" {
		return pendingFallbackEvent{}, false
	}
	for i, pf := range l.PendingQueue {
		if pf.Key == key {
			l.PendingQueue = append(l.PendingQueue[:i], l.PendingQueue[i+1:]...)
			return pf, true
		}
	}
	return pendingFallbackEvent{}, false
}

// addCanonicalCredit records one emitted canonical response_item awaiting its
// event_msg mirror. Call ONLY when this canonical did NOT already consume a
// preceding/deferred event_msg so one canonical can never cancel two events.
func (l *messageLedger) addCanonicalCredit(key string) {
	if l == nil || key == "" {
		return
	}
	l.touch(key)
	cnt := l.Values[key]
	cnt.Canonical++
	l.Values[key] = cnt
	l.trim()
}

// addEventCredit records one fallback event_msg that was already published at
// EOF (no next page existed when it was scanned).
func (l *messageLedger) addEventCredit(key string) {
	if l == nil || key == "" {
		return
	}
	l.touch(key)
	cnt := l.Values[key]
	cnt.Event++
	l.Values[key] = cnt
	l.trim()
}

// consumeEventCredit consumes one published-fallback Event credit one-to-one.
func (l *messageLedger) consumeEventCredit(key string) bool {
	if l == nil || key == "" {
		return false
	}
	cnt := l.Values[key]
	if cnt.Event > 0 {
		cnt.Event--
		l.Values[key] = cnt
		return true
	}
	return false
}

// consumeCanonicalCredit consumes one Canonical credit for an event_msg mirror.
func (l *messageLedger) consumeCanonicalCredit(key string) bool {
	if l == nil || key == "" {
		return false
	}
	cnt := l.Values[key]
	if cnt.Canonical > 0 {
		cnt.Canonical--
		l.Values[key] = cnt
		return true
	}
	return false
}

// enqueuePending pushes an unmatched event_msg onto the single unified pairing
// queue. If the queue exceeds maxMessageLedger, the oldest entry is evicted so
// the caller can flush it immediately and keep continuation memory bounded.
func (l *messageLedger) enqueuePending(ev pendingFallbackEvent) *pendingFallbackEvent {
	l.PendingQueue = append(l.PendingQueue, ev)
	if len(l.PendingQueue) > maxMessageLedger {
		oldest := l.PendingQueue[0]
		l.PendingQueue = l.PendingQueue[1:]
		return &oldest
	}
	return nil
}

// popPending removes and returns queued fallback events belonging to a turn
// other than currentTurnKey (or all queued events when flushAll is true).
func (l *messageLedger) popPending(currentTurnKey string, flushAll bool) []pendingFallbackEvent {
	if l == nil || len(l.PendingQueue) == 0 {
		return nil
	}
	if flushAll {
		flushed := l.PendingQueue
		l.PendingQueue = nil
		return flushed
	}
	var flushed []pendingFallbackEvent
	kept := l.PendingQueue[:0]
	for _, pf := range l.PendingQueue {
		if pf.TurnKey != currentTurnKey {
			flushed = append(flushed, pf)
		} else {
			kept = append(kept, pf)
		}
	}
	l.PendingQueue = kept
	return flushed
}

func decodeCodex(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput {
	return decodeCodexWithMore(records, ref, cursor, false)
}

func decodeCodexWithMore(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	hasMorePages bool,
) parseOutput {
	session := newCollectedSession("codex", ref)
	saved := codexContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	messages := newMessageLedger(saved.Messages)
	drafts := make([]collector.TurnDraft, 0, len(records))
	ownSessionKey := saved.OwnSessionKey
	foreign := saved.Foreign
	modelOffset := saved.ModelOffset
	hasModelOffset := saved.HasModelOffset
	model := ""
	if hasModelOffset {
		model = reconstructCodexModel(ref.Path, modelOffset, cursor.FileID)
	}
	turnKey := saved.TurnKey
	turnSeq := saved.TurnSeq
	lastTime := session.StartedAt
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		lastTime = cursor.Session.StartedAt
	}

	// Single unified pairing queue: every unmatched event_msg (whether from an
	// earlier page or the current page) enters messages.PendingQueue once.
	// Inline events in the current delta are also cached in livePending keyed
	// by (offset, recordSHA) so flushing works even when ref.Path is empty in
	// synthetic unit tests, while persisted continuation carries ONLY opaque
	// offsets + hashes.
	livePending := make(map[string]collector.TurnDraft)
	liveKey := func(pf pendingFallbackEvent) string {
		return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256
	}

	currentCont := func() codexContinuation {
		return codexContinuation{
			Tools:          tools,
			OwnSessionKey:  ownSessionKey,
			Foreign:        foreign,
			ModelOffset:    modelOffset,
			HasModelOffset: hasModelOffset,
			TurnKey:        turnKey,
			TurnSeq:        turnSeq,
			Messages:       messages,
		}
	}

	flushFallback := func(pf pendingFallbackEvent) {
		if draft, ok := livePending[liveKey(pf)]; ok {
			delete(livePending, liveKey(pf))
			messages.addEventCredit(pf.Key)
			drafts = append(drafts, draft)
			return
		}
		if draft, ok := reconstructCodexFallbackEvent(ref.Path, cursor.FileID, pf, lastTime); ok {
			messages.addEventCredit(pf.Key)
			drafts = append(drafts, draft)
		}
	}

	for _, record := range records {
		beforeDrafts := len(drafts)
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
		}
		occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
		if occurredAt.IsZero() {
			occurredAt = lastTime
		} else {
			lastTime = occurredAt
		}
		switch fieldString(object, "type") {
		case "session_meta":
			payload := nested(object, "payload")
			if headerTime := timestampFromAny(fieldRaw(payload, "timestamp")); !headerTime.IsZero() && session.StartedAt.IsZero() && cursor.Session == nil {
				session.StartedAt = headerTime
			} else if session.StartedAt.IsZero() && cursor.Session == nil && !occurredAt.IsZero() {
				session.StartedAt = occurredAt
			}
			if id := fieldString(payload, "id"); id != "" {
				key := opaqueKey("session", id)
				if ownSessionKey == "" {
					ownSessionKey = key
				}
				foreign = ownSessionKey != key
			}
			if git := nested(payload, "git"); git != nil {
				if branch := fieldString(git, "branch"); branch != "" {
					session.GitBranch = branch
				}
			}
		case "turn_context":
			payload := nested(object, "payload")
			if value := fieldString(payload, "model"); value != "" {
				model = value
				modelOffset = record.Offset
				hasModelOffset = true
			}
			if tid := firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id")); tid != "" {
				turnKey = opaqueKey("turn", tid)
			} else {
				turnSeq++
				turnKey = opaqueKey("turnseq", itoa(turnSeq))
			}
			for _, pf := range messages.popPending(turnKey, false) {
				flushFallback(pf)
			}
		case "compacted", "compaction":
			payload := nested(object, "payload")
			content := fieldString(payload, "message")
			if content == "" {
				content = fieldString(payload, "summary")
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   fieldString(payload, "id"),
				Role:            collector.RoleCompaction,
				Content:         content,
				NativeSeedHint:  foreign,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		case "response_item":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			entryID := fieldString(payload, "id")
			switch fieldString(payload, "type") {
			case "message":
				role := fieldString(payload, "role")
				if role != "user" && role != "assistant" {
					continue
				}
				text := contentText(fieldRaw(payload, "content"))
				if strings.TrimSpace(text) == "" {
					continue
				}
				pairKey := codexMirrorKey(turnKey, role, text)
				// Single-use one-to-one pairing:
				//   1. If an unmatched event_msg is waiting in PendingQueue
				//      (from an earlier page OR earlier in this page), consume
				//      exactly ONE queued event and emit this canonical record
				//      with its NativeEntryID (do NOT add a Canonical credit).
				//   2. Else if an earlier EOF poll already published a fallback
				//      event for this message, consume ONE Event credit and
				//      skip re-emitting so one native message never produces
				//      two duplicate turns.
				//   3. Else this canonical arrived first: record ONE Canonical
				//      credit so a subsequent event_msg mirror cancels cleanly.
				if consumed, ok := messages.consumePending(pairKey); ok {
					// Paired one-to-one with a queued (unpublished) event_msg.
					delete(livePending, liveKey(consumed))
				} else if messages.consumeEventCredit(pairKey) {
					// Already published as a fallback at an earlier EOF poll.
					continue
				} else {
					messages.addCanonicalCredit(pairKey)
				}
				resolved, ok := roleOf(role)
				if !ok {
					continue
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:   entryID,
					Role:            resolved,
					Model:           model,
					Content:         text,
					NativeSeedHint:  foreign,
					OccurredAt:      occurredAt,
					SourceOffsetEnd: record.EndOffset,
				})
			case "function_call", "custom_tool_call", "local_shell_call":
				payloadType := fieldString(payload, "type")
				name := fieldString(payload, "name")
				callID := fieldString(payload, "call_id")
				if callID == "" {
					callID = entryID
				}
				callInfo, structured, contentText := parseCodexToolCall(payloadType, name, payload)
				tools.record(callID, record, callInfo)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          callInfo.Name,
					ToolClass:         callInfo.Class,
					Content:           contentText,
					StructuredPayload: structured,
					FilesTouched:      targetPaths(callInfo.Targets),
					ToolTargets:       callInfo.Targets,
					TargetOverflow:    callInfo.Overflow,
					NativeSeedHint:    foreign,
					OccurredAt:        occurredAt,
					SourceOffsetEnd:   record.EndOffset,
				})
			case "function_call_output", "custom_tool_call_output":
				callID := fieldString(payload, "call_id")
				info, resolved := tools.resolve(callID, true, ref.Path, cursor.FileID, reconstructCodexCall)
				class := collector.ToolClassOther
				if resolved {
					class = info.Class
				}
				content, structuredOut := decodeStructuredOrText(fieldRaw(payload, "output"))
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     codexResultEntryID(entryID, callID),
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          info.Name,
					ToolClass:         class,
					Content:           content,
					StructuredPayload: structuredOut,
					FilesTouched:      targetPaths(info.Targets),
					ToolTargets:       info.Targets,
					TargetOverflow:    info.Overflow,
					NativeSeedHint:    foreign,
					OccurredAt:        occurredAt,
					SourceOffsetEnd:   record.EndOffset,
				})
			}
		case "event_msg":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			switch fieldString(payload, "type") {
			case "task_started":
				if tid := fieldString(payload, "turn_id"); tid != "" {
					turnKey = opaqueKey("turn", tid)
					for _, pf := range messages.popPending(turnKey, false) {
						flushFallback(pf)
					}
				}
				continue
			case "user_message", "agent_message":
			default:
				continue
			}
			role := "user"
			if fieldString(payload, "type") == "agent_message" {
				role = "assistant"
			}
			text := fieldString(payload, "message")
			if strings.TrimSpace(text) == "" {
				text = contentText(fieldRaw(payload, "content"))
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			pairKey := codexMirrorKey(turnKey, role, text)
			// 1. Pair one-to-one with an earlier canonical response_item.
			if messages.consumeCanonicalCredit(pairKey) {
				continue
			}
			// 2. Otherwise enqueue in the single unified PendingQueue so a
			// later canonical response_item (either later in this page or on
			// the next page) consumes it one-to-one and keeps its NativeEntryID.
			// Unmatched entries flush cleanly at the next turn boundary or EOF.
			resolved, ok := roleOf(role)
			if !ok {
				continue
			}
			pf := pendingFallbackEvent{
				Key:          pairKey,
				Offset:       record.Offset,
				EndOffset:    record.EndOffset,
				PrefixSHA256: record.PrefixSHA256,
				TailSHA256:   record.TailSHA256,
				RecordSHA256: lineSHA256(record.Line),
				TurnKey:      turnKey,
				ModelOffset:  modelOffset,
				HasModel:     hasModelOffset,
				Foreign:      foreign,
			}
			livePending[liveKey(pf)] = collector.TurnDraft{
				Role:               resolved,
				Model:              model,
				Content:            text,
				NativeSeedHint:     foreign,
				OccurredAt:         occurredAt,
				SourceOffsetEnd:    record.EndOffset,
				SourcePrefixSHA256: record.PrefixSHA256,
				SourceTailSHA256:   record.TailSHA256,
			}
			if evicted := messages.enqueuePending(pf); evicted != nil {
				flushFallback(*evicted)
			}
		}
		stampRecordCheckpoint(drafts, beforeDrafts, record, currentCont())
	}
	// At EOF (no further pages pending), flush any remaining deferred fallbacks
	// that never received a canonical response_item.
	if !hasMorePages {
		beforeFlush := len(drafts)
		for _, pf := range messages.popPending(turnKey, true) {
			flushFallback(pf)
		}
		if len(records) > 0 && beforeFlush < len(drafts) {
			stampRecordCheckpoint(drafts, beforeFlush, records[len(records)-1], currentCont())
		}
	}
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: currentCont(),
		Unsupported:  tools.lostCount(),
	}
}

// codexMirrorKey returns an opaque hashed key scoped to the native turn id,
// role, and content digest so canonical response_item and event_msg mirrors
// correlate regardless of timestamp drift or arrival order without persisting
// raw text or collapsing separate messages across turns.
func codexMirrorKey(turnKey, role, text string) string {
	return opaqueKey("codex_msg", turnKey+"\x00"+role+"\x00"+strings.TrimSpace(text))
}

func reconstructCodexModel(path string, offset int64, expectedFileID string) string {
	if path == "" || offset < 0 {
		return ""
	}
	line, err := readRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "turn_context" {
		return ""
	}
	return fieldString(nested(object, "payload"), "model")
}

func reconstructCodexFallbackEvent(
	path string,
	expectedFileID string,
	pf pendingFallbackEvent,
	fallbackTime time.Time,
) (collector.TurnDraft, bool) {
	if path == "" || pf.Offset < 0 || pf.RecordSHA256 == "" {
		return collector.TurnDraft{}, false
	}
	line, err := readRecordAt(path, pf.Offset, expectedFileID)
	if err != nil || lineSHA256(line) != pf.RecordSHA256 {
		return collector.TurnDraft{}, false
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "event_msg" {
		return collector.TurnDraft{}, false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return collector.TurnDraft{}, false
	}
	evType := fieldString(payload, "type")
	role := "user"
	if evType == "agent_message" {
		role = "assistant"
	} else if evType != "user_message" {
		return collector.TurnDraft{}, false
	}
	text := fieldString(payload, "message")
	if strings.TrimSpace(text) == "" {
		text = contentText(fieldRaw(payload, "content"))
	}
	if strings.TrimSpace(text) == "" {
		return collector.TurnDraft{}, false
	}
	resolved, ok := roleOf(role)
	if !ok {
		return collector.TurnDraft{}, false
	}
	occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = fallbackTime
	}
	model := ""
	if pf.HasModel {
		model = reconstructCodexModel(path, pf.ModelOffset, expectedFileID)
	}
	return collector.TurnDraft{
		Role:               resolved,
		Model:              model,
		Content:            text,
		NativeSeedHint:     pf.Foreign,
		OccurredAt:         occurredAt,
		SourceOffsetEnd:    pf.EndOffset,
		SourcePrefixSHA256: pf.PrefixSHA256,
		SourceTailSHA256:   pf.TailSHA256,
	}, true
}

func reconstructCodexCall(line []byte, callID string) (toolCallInfo, bool) {
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "response_item" {
		return toolCallInfo{}, false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return toolCallInfo{}, false
	}
	payloadType := fieldString(payload, "type")
	if payloadType != "function_call" && payloadType != "custom_tool_call" && payloadType != "local_shell_call" {
		return toolCallInfo{}, false
	}
	id := fieldString(payload, "call_id")
	if id == "" {
		id = fieldString(payload, "id")
	}
	if id != callID {
		return toolCallInfo{}, false
	}
	name := fieldString(payload, "name")
	callInfo, _, _ := parseCodexToolCall(payloadType, name, payload)
	return callInfo, true
}

// codexSingleInput returns the SINGLE provider-evidenced payload input field
// for a Codex tool call. If both `arguments` and `input` are present and
// non-null/non-empty, competing is true so classification and target proof fail
// closed rather than letting classification inspect one field while target
// extraction parses another.
func codexSingleInput(payload jsonObject) (raw json.RawMessage, competing bool) {
	if payload == nil {
		return nil, false
	}
	args := fieldRaw(payload, "arguments")
	inp := fieldRaw(payload, "input")
	hasArgs := len(args) > 0 && string(args) != "null"
	hasInp := len(inp) > 0 && string(inp) != "null"
	if hasArgs && hasInp {
		return nil, true
	}
	if hasArgs {
		return args, false
	}
	if hasInp {
		return inp, false
	}
	return nil, false
}

// parseCodexToolCall uses ONE provider-evidenced input value for BOTH tool
// classification and exhaustive target extraction. For apply_patch, both
// classification and target parsing require the exact same input shape to
// pass a complete exhaustive parse with zero competing fields.
func parseCodexToolCall(payloadType, name string, payload jsonObject) (toolCallInfo, json.RawMessage, string) {
	rawInput, competing := codexSingleInput(payload)
	if competing {
		// Fail closed on competing arguments + input payloads.
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassOther,
			Overflow: true,
		}, nil, ""
	}
	structured := normalizeArguments(rawInput)
	contentText := ""
	if len(structured) == 0 {
		contentText, _ = decodeStructuredOrText(rawInput)
	}
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		// Select ONE input shape: structured JSON object if present, otherwise
		// raw JSON string (custom_tool_call freeform patch).
		patchInput := structured
		if len(patchInput) == 0 {
			patchInput = rawInput
		}
		class := codexToolClass(payloadType, name, payload, patchInput)
		if class != collector.ToolClassFile {
			return toolCallInfo{
				Name:     name,
				Class:    class,
				Overflow: true,
			}, structured, contentText
		}
		extracted := extractApplyPatchTargets(patchInput)
		if extracted.Overflow || len(extracted.Targets) == 0 {
			return toolCallInfo{
				Name:     name,
				Class:    collector.ToolClassOther,
				Overflow: true,
			}, structured, contentText
		}
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassFile,
			Targets:  extracted.Targets,
			Overflow: false,
		}, structured, contentText
	}
	class := codexToolClass(payloadType, name, payload, structured)
	allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
	extracted := extractToolTargets(name, structured, allowMissing)
	return toolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}, structured, contentText
}

// codexToolClass checks native payload type, shell evidence, and MCP evidence
// BEFORE the file-tool name allowlist so shell/MCP invocations and arbitrary
// custom_tool_call invocations (except Codex's built-in apply_patch with
// an exhaustively parsed single-source patch input) can never pass as built-in
// file tools on bare name alone.
func codexToolClass(payloadType, name string, payload jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case hasMCPMetadata(payload), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, codexShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case payloadType == "custom_tool_call":
		// Codex's custom_tool_call carries custom/freeform tools; only Codex's
		// built-in apply_patch whose single input passes exhaustive patch
		// parsing is a bounded file tool. All other custom_tool_call names fail
		// closed as Other.
		if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
			if _, competing := codexSingleInput(payload); competing {
				return collector.ToolClassOther
			}
			input := structured
			if len(input) == 0 && payload != nil {
				input, _ = codexSingleInput(payload)
			}
			if codexValidPatchInput(input) {
				return collector.ToolClassFile
			}
		}
		return collector.ToolClassOther
	case nameIn(name, codexFileTools):
		if !codexFileSchemaValid(name, structured) {
			return collector.ToolClassOther
		}
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func codexValidPatchInput(input json.RawMessage) bool {
	extracted := extractApplyPatchTargets(input)
	return !extracted.Overflow && len(extracted.Targets) > 0
}

// codexFileSchemaValid checks that a built-in function_call file tool uses a
// recognized structured schema whose keys do not include unknown extra path or
// command fields that target extraction could miss.
func codexFileSchemaValid(name string, structured json.RawMessage) bool {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return codexValidPatchInput(structured)
	}
	object, ok := decodeObject(structured)
	if !ok || len(object) == 0 {
		return false
	}
	for key := range object {
		switch key {
		case "file_path", "filePath", "path", "notebook_path", "notebookPath",
			"file", "target_file", "targetFile", "filepath",
			"files", "paths", "file_paths",
			"offset", "limit", "start_line", "end_line", "line", "lines",
			"content", "old_string", "new_string", "old_str", "new_str",
			"replace_all", "pattern", "query", "glob", "include", "exclude",
			"depth", "max_depth", "recursive", "encoding", "view_range",
			"indentation", "mode":
		default:
			return false
		}
	}
	return true
}
func codexResultEntryID(entryID, callID string) string {
	if entryID != "" {
		return entryID
	}
	if callID == "" {
		return ""
	}
	return callID + ":result"
}
