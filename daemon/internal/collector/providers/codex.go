package providers

import (
	"context"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const codexInitialTurnKey = "__initial__"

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

// codexContinuation persists ONLY bounded, opaque non-secret continuation state:
// hashed pending call keys + byte offsets, hashed session/turn markers, byte
// offset of the last turn_context model record, and bounded hashed mirror
// pairing state. Raw transcript text, file paths, branch names, or model names
// are NEVER persisted.
type codexContinuation struct {
	Tools          *toolLedger        `json:"t,omitempty"`
	OwnSessionKey  string             `json:"os,omitempty"`
	Foreign        bool               `json:"f,omitempty"`
	ModelOffset    int64              `json:"mo,omitempty"`
	HasModelOffset bool               `json:"hm,omitempty"`
	TurnKey        string             `json:"tk,omitempty"`
	TurnSeq        int                `json:"ts,omitempty"`
	Messages       *codexMessageState `json:"m,omitempty"`
}

// pendingFallbackEvent records an unpaired event_msg using ONLY opaque byte
// offset and SHA-256 fingerprint (never raw text) until either a matching
// canonical response_item consumes it one-to-one or a turn/EOF boundary
// flushes it.
type pendingFallbackEvent struct {
	Key          string `json:"k"`
	Offset       int64  `json:"o"`
	EndOffset    int64  `json:"eo,omitempty"`
	RecordSHA256 string `json:"h"`
	TurnKey      string `json:"tk,omitempty"`
	ModelOffset  int64  `json:"mo,omitempty"`
	HasModel     bool   `json:"hm,omitempty"`
	Foreign      bool   `json:"f,omitempty"`
}

type codexMirrorCount struct {
	Canonical int `json:"c,omitempty"`
	Event     int `json:"e,omitempty"`
}

type codexMessageState struct {
	Counts           map[string]codexMirrorCount `json:"v,omitempty"`
	Order            []string                    `json:"o,omitempty"`
	Pending          []pendingFallbackEvent      `json:"pf,omitempty"`
	PublishedTurnKey string                      `json:"ptk,omitempty"`
	PublishedEvents  map[string]int              `json:"pe,omitempty"`
}

func normalizeCodexTurnKey(turnKey string) string {
	if turnKey == "" {
		return codexInitialTurnKey
	}
	return turnKey
}

func newCodexMessageState(s *codexMessageState) *codexMessageState {
	if s == nil {
		return &codexMessageState{
			Counts:          make(map[string]codexMirrorCount, 16),
			PublishedEvents: make(map[string]int, 16),
		}
	}
	if s.Counts == nil {
		s.Counts = make(map[string]codexMirrorCount, 16)
	}
	if s.PublishedEvents == nil {
		s.PublishedEvents = make(map[string]int, 16)
	}
	return s
}

func (s *codexMessageState) addCanonical(key string) {
	if key == "" {
		return
	}
	if _, ok := s.Counts[key]; !ok {
		s.Order = append(s.Order, key)
	}
	c := s.Counts[key]
	c.Canonical++
	s.Counts[key] = c
	for len(s.Order) > maxMessageLedger {
		oldest := s.Order[0]
		s.Order = s.Order[1:]
		delete(s.Counts, oldest)
	}
}

func (s *codexMessageState) consumeCanonical(key string) bool {
	c := s.Counts[key]
	if c.Canonical <= 0 {
		return false
	}
	c.Canonical--
	s.Counts[key] = c
	return true
}

func (s *codexMessageState) addPublishedEvent(turnKey, key string) {
	if key == "" {
		return
	}
	turnKey = normalizeCodexTurnKey(turnKey)
	if s.PublishedTurnKey != turnKey {
		clear(s.PublishedEvents)
		s.PublishedTurnKey = turnKey
	}
	s.PublishedEvents[key]++
}

func (s *codexMessageState) consumePublishedEvent(turnKey, key string) bool {
	turnKey = normalizeCodexTurnKey(turnKey)
	if s.PublishedTurnKey == turnKey && s.PublishedEvents[key] > 0 {
		s.PublishedEvents[key]--
		if s.PublishedEvents[key] == 0 {
			delete(s.PublishedEvents, key)
		}
		return true
	}
	c := s.Counts[key]
	if c.Event > 0 {
		c.Event--
		s.Counts[key] = c
		return true
	}
	return false
}

func (s *codexMessageState) resetTurn(newTurnKey string) {
	newTurnKey = normalizeCodexTurnKey(newTurnKey)
	if s.PublishedTurnKey != "" && s.PublishedTurnKey != newTurnKey {
		clear(s.PublishedEvents)
		s.PublishedTurnKey = ""
	}
}

func (s *codexMessageState) consumePending(key string) (pendingFallbackEvent, bool) {
	for i, pf := range s.Pending {
		if pf.Key == key {
			s.Pending = append(s.Pending[:i], s.Pending[i+1:]...)
			return pf, true
		}
	}
	return pendingFallbackEvent{}, false
}

func (s *codexMessageState) popPending(currentTurnKey string, flushAll bool) []pendingFallbackEvent {
	if len(s.Pending) == 0 {
		return nil
	}
	if flushAll {
		out := s.Pending
		s.Pending = nil
		return out
	}
	currentTurnKey = normalizeCodexTurnKey(currentTurnKey)
	var out []pendingFallbackEvent
	kept := s.Pending[:0]
	for _, pf := range s.Pending {
		if normalizeCodexTurnKey(pf.TurnKey) != currentTurnKey {
			out = append(out, pf)
		} else {
			kept = append(kept, pf)
		}
	}
	s.Pending = kept
	return out
}

// activeProofCount returns the total bounded proof entries across both
// currently-published same-turn events AND the entire pending queue (so
// retained prior-turn entries can never accumulate unboundedly across pages).
func (s *codexMessageState) activeProofCount(turnKey string) int {
	turnKey = normalizeCodexTurnKey(turnKey)
	total := len(s.Pending)
	if s.PublishedTurnKey == turnKey {
		for _, cnt := range s.PublishedEvents {
			if cnt > 0 {
				total += cnt
			}
		}
	}
	return total
}

type codexParseResult struct {
	parseOutput
	Fenced         bool
	FenceOff       int64
	FencePre       string
	FenceTai       string
	OversizedMore  bool
	RetiredCont    codexContinuation
	HasRetiredCont bool
}

func codexMirrorKey(turnKey, role, text string) string {
	return opaqueKey("codex_msg", normalizeCodexTurnKey(turnKey)+"\x00"+role+"\x00"+strings.TrimSpace(text))
}

func (Codex) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONLVerified(ctx, ref, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	if scan.Rewritten {
		cursor.Continuation = nil
		cursor.LastTurnSeq = 0
		cursor.CommittedOffset = 0
		cursor.PrefixSHA256 = ""
		cursor.TailSHA256 = ""
		cursor.Session = nil
	}
	output := decodeCodexRecordsWithFence(scan.Records, ref, cursor, scan.More, scan.OversizedSingleLine, scan.FileID)
	delta := collector.DeltaFromScan(scan, output.Turns)
	if output.Fenced {
		// P2-3: A transient reconstruction failure on an older deferred event
		// fenced progress before consuming later records so strict monotonic
		// turn_seq ordering is preserved. Keep NextOffset at the last verified
		// pre-fence offset and stop this poll cleanly (More=false) for retry.
		delta.NextOffset = output.FenceOff
		delta.PrefixSHA256 = output.FencePre
		delta.TailSHA256 = output.FenceTai
		delta.More = output.OversizedMore
		if output.OversizedMore {
			// Settled older pending work ahead of an unconsumed >64 MiB line:
			// do not mark this pre-oversized flush as OversizedSingleLine or
			// stop the local poll budget before the oversized line is isolated.
			delta.OversizedSingleLine = false
			delta.OversizedRecordOffsetEnd = 0
			delta.LocalBudgetStopped = false
		}
	}
	if output.HasRetiredCont {
		delta.RetiredContinuation = encodeContinuation(output.RetiredCont)
		delta.HasRetiredCont = true
	}
	if output.Session != nil {
		delta.FallbackTime = output.Session.StartedAt
		delta.Session = output.Session
	}
	delta.Unsupported = output.Unsupported
	delta.Continuation = encodeContinuation(output.Continuation)
	return delta, nil
}

func decodeCodex(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput {
	return decodeCodexRecords(records, ref, cursor, false, cursor.FileID)
}

func decodeCodexRecords(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	hasMorePages bool,
	expectedFileID string,
) parseOutput {
	return decodeCodexRecordsWithFence(records, ref, cursor, hasMorePages, false, expectedFileID).parseOutput
}

func decodeCodexRecordsWithFence(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	hasMorePages bool,
	oversizedSingleLine bool,
	expectedFileID string,
) codexParseResult {
	session := newCollectedSession("codex", ref)
	if cursor.Session != nil {
		copied := *cursor.Session
		session = &copied
	}
	saved := codexContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	messages := newCodexMessageState(saved.Messages)
	drafts := make([]collector.TurnDraft, 0, len(records))
	ownSessionKey := saved.OwnSessionKey
	foreign := saved.Foreign
	modelOffset := saved.ModelOffset
	hasModelOffset := saved.HasModelOffset
	modelCache := make(map[int64]string, 4)
	model := ""
	if hasModelOffset {
		model = reconstructCodexModel(ref.Path, modelOffset, expectedFileID, modelCache)
	}
	turnKey := normalizeCodexTurnKey(saved.TurnKey)
	turnSeq := saved.TurnSeq
	lastTime := session.StartedAt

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

	lastOffset := cursor.CommittedOffset
	lastPrefix := cursor.PrefixSHA256
	lastTail := cursor.TailSHA256
	lostDeferred := 0
	fenced := false
	// Save pre-loop continuation/session baseline so that if an EOF flush
	// discovers a transient I/O failure reconstructing a carried-over
	// current-turn pending fallback event (queued on an earlier page), we roll
	// back any newer same-turn drafts & offset progress from this page instead
	// of emitting newer turns ahead of the unresolved older event (P2-3).
	preLoopDrafts := 0
	var preLoopSession *collector.CollectedSession
	var preLoopCont codexContinuation
	hasCarriedPending := false
	var preLoopOff int64
	var preLoopPre, preLoopTai string
	preLoopLostDeferred := 0

	// flushDeferred attempts to emit eligible pending fallback events in strict
	// FIFO order. If reconstructing an older deferred event hits a transient I/O
	// error, it IMMEDIATELY stops flushing (preserving the failed entry AND all
	// subsequent pending entries in FIFO order) and returns true so the caller
	// fences progress and NEVER emits newer turns ahead of the failed older
	// event (P2-3).
	flushDeferred := func(offset int64, prefix, tail, activeTurn string, flushAll bool) bool {
		flushed := messages.popPending(activeTurn, flushAll)
		if len(flushed) == 0 {
			return false
		}
		activeTurn = normalizeCodexTurnKey(activeTurn)
		savedQueue := messages.Pending
		var sessionSnap *collector.CollectedSession
		if session != nil {
			copied := *session
			sessionSnap = &copied
		}
		for i, pf := range flushed {
			var draft collector.TurnDraft
			var ok bool
			var reconStatus codexReconStatus
			if d, found := livePending[liveKey(pf)]; found {
				delete(livePending, liveKey(pf))
				draft, ok, reconStatus = d, true, codexReconOK
			} else {
				draft, reconStatus = reconstructCodexFallbackEvent(ref.Path, expectedFileID, pf, lastTime, modelCache)
				ok = reconStatus == codexReconOK
			}
			if !ok {
				switch reconStatus {
				case codexReconTransient:
					// P2-3: Fence progress immediately! Retain the failed event
					// AND all remaining unflushed events in exact FIFO order so
					// no later turn can receive an earlier immutable turn_seq.
					remaining := flushed[i:]
					combined := make([]pendingFallbackEvent, 0, len(remaining)+len(savedQueue))
					combined = append(combined, remaining...)
					combined = append(combined, savedQueue...)
					messages.Pending = combined
					return true
				case codexReconTerminal:
					// P2-3: Terminal hash/identity/decode mismatch — surface a
					// diagnostic via ParseDelta.Unsupported rather than
					// silently discarding the deferred event.
					lostDeferred++
				}
				continue
			}
			if normalizeCodexTurnKey(pf.TurnKey) == activeTurn {
				messages.addPublishedEvent(pf.TurnKey, pf.Key)
			}
			remaining := flushed[i+1:]
			if len(remaining) > 0 || len(savedQueue) > 0 {
				combined := make([]pendingFallbackEvent, 0, len(remaining)+len(savedQueue))
				combined = append(combined, remaining...)
				combined = append(combined, savedQueue...)
				messages.Pending = combined
			} else {
				messages.Pending = nil
			}
			contSnap := encodeContinuation(currentCont())
			messages.Pending = savedQueue

			draft.SourceOffsetEnd = offset
			draft.SourcePrefixSHA256 = prefix
			draft.SourceTailSHA256 = tail
			if pf.EndOffset > 0 {
				draft.OriginOffsetEnd = pf.EndOffset
			}
			draft.RecordContinuation = contSnap
			if sessionSnap != nil {
				copied := *sessionSnap
				draft.RecordSession = &copied
			}
			draft.DeferredCheckpoint = true
			drafts = append(drafts, draft)
		}
		messages.Pending = savedQueue
		return false
	}

	// Flush any prior-turn pending fallbacks before consuming new records.
	if len(messages.Pending) > 0 {
		if flushDeferred(lastOffset, lastPrefix, lastTail, turnKey, false) {
			fenced = true
		}
	}
	if !fenced && len(messages.Pending) > 0 {
		hasCarriedPending = true
		preLoopDrafts = len(drafts)
		preLoopOff, preLoopPre, preLoopTai = lastOffset, lastPrefix, lastTail
		preLoopLostDeferred = lostDeferred
		if session != nil {
			copied := *session
			preLoopSession = &copied
		}
		// Snapshot the exact pre-loop continuation via JSON round-trip so maps
		// and slices (Pending, Counts, PublishedEvents, Tools) are isolated.
		if raw := encodeContinuation(currentCont()); len(raw) > 0 {
			_ = decodeContinuation(collector.SourceCursor{Continuation: raw}, &preLoopCont)
		}
	}

	var retiredCont codexContinuation
	hasRetiredCont := false

	for _, record := range records {
		if fenced {
			break
		}
		beforeDrafts := len(drafts)
		object, ok := decodeObject(record.Line)
		if !ok {
			lastOffset, lastPrefix, lastTail = record.EndOffset, record.PrefixSHA256, record.TailSHA256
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
				modelCache[record.Offset] = value
			}
			nextTurnKey := turnKey
			nextTurnSeq := turnSeq
			if tid := firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id")); tid != "" {
				nextTurnKey = opaqueKey("turn", tid)
			} else {
				nextTurnSeq++
				nextTurnKey = opaqueKey("turnseq", itoa(nextTurnSeq))
			}
			if flushDeferred(lastOffset, lastPrefix, lastTail, nextTurnKey, false) {
				fenced = true
				break
			}
			turnKey, turnSeq = nextTurnKey, nextTurnSeq
			messages.resetTurn(turnKey)

		case "compacted", "compaction":
			payload := nested(object, "payload")
			content := firstNonEmpty(fieldString(payload, "message"), fieldString(payload, "summary"))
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
				break
			}
			entryID := fieldString(payload, "id")
			switch fieldString(payload, "type") {
			case "message":
				role := fieldString(payload, "role")
				if role != "user" && role != "assistant" {
					break
				}
				text := contentText(fieldRaw(payload, "content"))
				if strings.TrimSpace(text) == "" {
					break
				}
				pairKey := codexMirrorKey(turnKey, role, text)
				if messages.consumePublishedEvent(turnKey, pairKey) {
					break
				}
				if consumed, okP := messages.consumePending(pairKey); okP {
					delete(livePending, liveKey(consumed))
				} else {
					messages.addCanonical(pairKey)
				}
				resolved, ok := roleOf(role)
				if !ok {
					break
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
				callID := firstNonEmpty(fieldString(payload, "call_id"), entryID)
				callInfo, structured, contentStr := parseCodexToolCall(payloadType, name, payload)
				tools.record(callID, record, callInfo)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          callInfo.Name,
					ToolClass:         callInfo.Class,
					Content:           contentStr,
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
				info, resolved := tools.resolve(callID, true, ref.Path, expectedFileID, reconstructCodexCall)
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
				break
			}
			switch fieldString(payload, "type") {
			case "task_started":
				if tid := fieldString(payload, "turn_id"); tid != "" {
					nextTurnKey := opaqueKey("turn", tid)
					if flushDeferred(lastOffset, lastPrefix, lastTail, nextTurnKey, false) {
						fenced = true
						break
					}
					turnKey = nextTurnKey
					messages.resetTurn(turnKey)
				}
			case "user_message", "agent_message":
				role := "user"
				if fieldString(payload, "type") == "agent_message" {
					role = "assistant"
				}
				text := fieldString(payload, "message")
				if strings.TrimSpace(text) == "" {
					text = contentText(fieldRaw(payload, "content"))
				}
				if strings.TrimSpace(text) == "" {
					break
				}
				pairKey := codexMirrorKey(turnKey, role, text)
				if messages.consumeCanonical(pairKey) {
					break
				}
				if oversizedSingleLine && len(records) == 1 && len(messages.Pending) > 0 {
					// Settle ALL older same-turn pending events FIRST in strict
					// FIFO order at the pre-oversized checkpoint (lastOffset)
					// before consuming this isolated >64 MiB fallback record.
					// On any transient reconstruction error, fence immediately;
					// on success, checkpoint the older pending work and leave
					// the >64 MiB line unconsumed for the next scan pass so
					// strict FIFO turn_seq order and Rule 3 isolation both hold.
					transient := flushDeferred(lastOffset, lastPrefix, lastTail, turnKey, true)
					return codexParseResult{
						parseOutput: parseOutput{
							Session:      session,
							Turns:        drafts,
							Continuation: currentCont(),
							Unsupported:  tools.lostCount() + lostDeferred,
						},
						Fenced:        true,
						FenceOff:      lastOffset,
						FencePre:      lastPrefix,
						FenceTai:      lastTail,
						OversizedMore: !transient,
					}
				}
				resolved, ok := roleOf(role)
				if !ok {
					break
				}
				if messages.activeProofCount(turnKey) >= maxMessageLedger {
					// Beyond the bounded mirror proof cap, emit directly without
					// adding unbounded continuation entries.
					drafts = append(drafts, collector.TurnDraft{
						Role:            resolved,
						Model:           model,
						Content:         text,
						NativeSeedHint:  foreign,
						OccurredAt:      occurredAt,
						SourceOffsetEnd: record.EndOffset,
					})
					break
				}
				pf := pendingFallbackEvent{
					Key:          pairKey,
					Offset:       record.Offset,
					EndOffset:    record.EndOffset,
					RecordSHA256: lineSHA256(record.Line),
					TurnKey:      turnKey,
					ModelOffset:  modelOffset,
					HasModel:     hasModelOffset,
					Foreign:      foreign,
				}
				livePending[liveKey(pf)] = collector.TurnDraft{
					Role:            resolved,
					Model:           model,
					Content:         text,
					NativeSeedHint:  foreign,
					OccurredAt:      occurredAt,
					OriginOffsetEnd: record.EndOffset,
				}
				messages.Pending = append(messages.Pending, pf)
			}
		}

		if fenced {
			break
		}
		lastOffset, lastPrefix, lastTail = record.EndOffset, record.PrefixSHA256, record.TailSHA256
		if beforeDrafts < len(drafts) && !drafts[beforeDrafts].DeferredCheckpoint {
			stampRecordCheckpoint(drafts, beforeDrafts, record, currentCont())
			if session != nil {
				for i := beforeDrafts; i < len(drafts); i++ {
					copied := *session
					drafts[i].RecordSession = &copied
				}
			}
		}
	}

	if !fenced && oversizedSingleLine && len(records) == 1 && len(messages.Pending) > 0 {
		// All older pending events were settled before consuming this isolated
		// >64 MiB fallback line, so messages.Pending now contains ONLY the
		// fallback queued from this exact line. Capture the pre-publish
		// continuation (with Pending cleared, without adding PublishedEvents
		// credit) so Rule 3 zero-ACK retirement advances past the oversized
		// line without suppressing a subsequent same-text canonical record.
		oversizedEnd := records[0].EndOffset
		if len(messages.Pending) == 1 && messages.Pending[0].EndOffset == oversizedEnd {
			savedPending := messages.Pending
			messages.Pending = nil
			if raw := encodeContinuation(currentCont()); len(raw) > 0 {
				if decodeContinuation(collector.SourceCursor{Continuation: raw}, &retiredCont) {
					hasRetiredCont = true
				}
			}
			messages.Pending = savedPending
			if hasMorePages {
				if flushDeferred(lastOffset, lastPrefix, lastTail, turnKey, true) {
					fenced = true
				}
			}
		}
	}

	if !fenced && !hasMorePages {
		// P2-3: Before flushing current-turn deferred events at EOF, inspect
		// carried-over pending events (queued on an earlier page, so not in
		// livePending). If any carried-over event fails reconstruction with a
		// transient I/O error, roll back to the pre-loop checkpoint so newer
		// same-turn drafts & offset progress NEVER advance ahead of the
		// unresolved older event. When all carried-over events reconstruct
		// cleanly and newer drafts were emitted on this page, emit the older
		// carried-over events BEFORE the newer same-turn drafts so monotonic
		// turn_seq ordering matches transcript order.
		if hasCarriedPending && len(messages.Pending) > 0 {
			reconstructedCarried := make(map[string]collector.TurnDraft, len(messages.Pending))
			hasCarriedToEmit := false
			for _, pf := range messages.Pending {
				if _, inLive := livePending[liveKey(pf)]; inLive {
					continue
				}
				d, status := reconstructCodexFallbackEvent(ref.Path, expectedFileID, pf, lastTime, modelCache)
				if status == codexReconTransient {
					return codexParseResult{
						parseOutput: parseOutput{
							Session:      preLoopSession,
							Turns:        drafts[:preLoopDrafts],
							Continuation: preLoopCont,
							Unsupported:  preLoopLostDeferred,
						},
						Fenced:   true,
						FenceOff: preLoopOff,
						FencePre: preLoopPre,
						FenceTai: preLoopTai,
					}
				}
				if status == codexReconOK {
					reconstructedCarried[liveKey(pf)] = d
					hasCarriedToEmit = true
				}
			}
			for k, d := range reconstructedCarried {
				livePending[k] = d
			}
			if hasCarriedToEmit && len(drafts) > preLoopDrafts {
				pageDrafts := append([]collector.TurnDraft(nil), drafts[preLoopDrafts:]...)
				drafts = drafts[:preLoopDrafts]
				// Flush carried-over events first, anchored at preLoopOff so
				// partial-ACK revocation cannot jump ahead of pageDrafts.
				carried := make([]pendingFallbackEvent, 0, len(reconstructedCarried))
				currentPage := make([]pendingFallbackEvent, 0, len(messages.Pending))
				for _, pf := range messages.Pending {
					if _, isCarried := reconstructedCarried[liveKey(pf)]; isCarried {
						carried = append(carried, pf)
					} else {
						currentPage = append(currentPage, pf)
					}
				}
				// Keep currentPage in Pending while flushing carried so
				// RecordContinuation snapshots on carried drafts do not lose
				// currentPage entries, and ensure carried drafts reflect
				// preLoopCont's pre-page state rather than post-page state.
				savedMessages := messages
				savedTools := tools
				savedOwn := ownSessionKey
				savedForeign := foreign
				savedModelOff := modelOffset
				savedHasModel := hasModelOffset
				savedTurnKey := turnKey
				savedTurnSeq := turnSeq
				savedSession := session
				if preLoopCont.Messages != nil {
					messages = newCodexMessageState(preLoopCont.Messages)
				}
				beforeCarriedTurnKey := normalizeCodexTurnKey(messages.PublishedTurnKey)
				beforeCarriedPublished := make(map[string]int, len(messages.PublishedEvents))
				for k, cnt := range messages.PublishedEvents {
					beforeCarriedPublished[k] = cnt
				}
				messages.Pending = carried
				tools = newToolLedger(preLoopCont.Tools)
				ownSessionKey = preLoopCont.OwnSessionKey
				foreign = preLoopCont.Foreign
				modelOffset = preLoopCont.ModelOffset
				hasModelOffset = preLoopCont.HasModelOffset
				turnKey = normalizeCodexTurnKey(preLoopCont.TurnKey)
				turnSeq = preLoopCont.TurnSeq
				session = preLoopSession
				_ = flushDeferred(preLoopOff, preLoopPre, preLoopTai, turnKey, true)
				// Restore post-page state and propagate ONLY the newly emitted
				// carried published-event delta (never pre-existing credits
				// already present in savedMessages and per-record snapshots).
				publishedTurnKey := messages.PublishedTurnKey
				publishedCarriedDelta := make(map[string]int, len(messages.PublishedEvents))
				for k, cnt := range messages.PublishedEvents {
					prior := 0
					if normalizeCodexTurnKey(publishedTurnKey) == beforeCarriedTurnKey {
						prior = beforeCarriedPublished[k]
					}
					delta := cnt - prior
					if delta <= 0 {
						continue
					}
					publishedCarriedDelta[k] = delta
					for range delta {
						savedMessages.addPublishedEvent(publishedTurnKey, k)
					}
				}
				messages = savedMessages
				tools = savedTools
				ownSessionKey = savedOwn
				foreign = savedForeign
				modelOffset = savedModelOff
				hasModelOffset = savedHasModel
				turnKey = savedTurnKey
				turnSeq = savedTurnSeq
				session = savedSession
				messages.Pending = currentPage
				// Patch each page draft's own RecordContinuation in place:
				// remove only the carried-over events that were flushed before
				// pageDrafts and record their published-event keys when the
				// draft shares the same turn. Preserve every draft's exact
				// parser state at its own byte offset so later current-page
				// pending events are never leaked onto earlier checkpoints.
				for i := range pageDrafts {
					if len(pageDrafts[i].RecordContinuation) == 0 {
						continue
					}
					var snap codexContinuation
					if !decodeContinuation(collector.SourceCursor{Continuation: pageDrafts[i].RecordContinuation}, &snap) {
						continue
					}
					if snap.Messages != nil {
						snap.Messages = newCodexMessageState(snap.Messages)
						if len(snap.Messages.Pending) > 0 {
							filtered := snap.Messages.Pending[:0]
							for _, pf := range snap.Messages.Pending {
								if _, isCarried := reconstructedCarried[liveKey(pf)]; !isCarried {
									filtered = append(filtered, pf)
								}
							}
							snap.Messages.Pending = filtered
						}
						if len(publishedCarriedDelta) > 0 && normalizeCodexTurnKey(snap.TurnKey) == normalizeCodexTurnKey(publishedTurnKey) {
							for k, delta := range publishedCarriedDelta {
								for range delta {
									snap.Messages.addPublishedEvent(publishedTurnKey, k)
								}
							}
						}
					}
					pageDrafts[i].RecordContinuation = encodeContinuation(snap)
				}
				drafts = append(drafts, pageDrafts...)
			}
		}
		if flushDeferred(lastOffset, lastPrefix, lastTail, turnKey, true) {
			fenced = true
		}
	}

	return codexParseResult{
		parseOutput: parseOutput{
			Session:      session,
			Turns:        drafts,
			Continuation: currentCont(),
			Unsupported:  tools.lostCount() + lostDeferred,
		},
		Fenced:         fenced,
		FenceOff:       lastOffset,
		FencePre:       lastPrefix,
		FenceTai:       lastTail,
		RetiredCont:    retiredCont,
		HasRetiredCont: hasRetiredCont,
	}
}
