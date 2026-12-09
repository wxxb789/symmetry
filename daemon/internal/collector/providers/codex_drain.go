package providers

import (
	"context"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type codexChunkEvent struct {
	pairKey    string
	role       collector.Role
	text       string
	occurredAt time.Time
	model      string
	foreign    bool
	ordinal    int // 1-based occurrence ordinal of pairKey in [FenceOffset, BoundaryOffset)
	offset     int64
	endOffset  int64
	prefixSHA  string
	tailSHA    string
}

type codexPollBudget struct {
	recordsLeft int
	bytesLeft   int64
	exhausted   bool
}

func newCodexPollBudget() *codexPollBudget {
	return &codexPollBudget{
		recordsLeft: codexDrainPollRecordCap,
		bytesLeft:   codexDrainPollMaxBytes,
	}
}

func (b *codexPollBudget) spendRecord(recBytes int64) bool {
	if b.recordsLeft <= 0 || b.bytesLeft <= 0 {
		b.exhausted = true
		return false
	}
	b.recordsLeft--
	if recBytes < 1 {
		recBytes = 1
	}
	b.bytesLeft -= recBytes
	if b.recordsLeft <= 0 || b.bytesLeft <= 0 {
		b.exhausted = true
	}
	return true
}

// codexRunClosedTurnDrainStep executes ONE strictly bounded step of the
// two-phase closed-turn drain within [drain.FenceOffset, drain.BoundaryOffset):
//
//   - Verifies [FenceOffset, BoundaryEndOff) by content digests (never mtime).
//     If mutated after B1 ACKed canonicals through CanonDrainOffset, preserves
//     B1Ack for [FenceOffset, CanonDrainOffset) when that prefix is still
//     content-intact so already-ACKed canonicals are NEVER replayed (P1-R9b).
//   - Main cursor offset stays at FenceOffset until B2 completes BoundaryOffset;
//     B1 suffix session_meta is isolated until final boundary commit (P2-R10e).
//   - Once B2 publishes its first fallback, ReliedRange records content digests
//     of [FenceOffset, BoundaryEndOff) so any later truncation/replacement of
//     the closing boundary triggers a rewrite (IncarnationSeq += 1, P2-R10c).
//   - Enforces a strict per-poll record/byte budget across ALL drain sub-phases
//     (B1 scan, B2 chunk collection, B2 chunk counting), persisting resumable
//     progress and returning More=true whenever budget is exhausted (P2-R10b).
func codexRunClosedTurnDrainStep(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	records []collector.Record,
	startIdx int,
	tools *toolLedger,
	messages *messageLedger,
	session *collector.CollectedSession,
	turnKey *string,
	turnSeq *int,
	ownSessionKey *string,
	foreign *bool,
	modelOffset *int64,
	hasModelOffset *bool,
	model *string,
	lastTime *time.Time,
	drafts *[]collector.TurnDraft,
	currentCont func() codexContinuation,
) (stopCoord codexCheckpointCoord, aborted bool, completed bool, rewritten bool) {
	drain := messages.ClosedDrain
	fenceCoord := codexCheckpointCoord{
		offsetEnd: drain.FenceOffset,
		prefixSHA: drain.FencePrefixSHA,
		tailSHA:   drain.FenceTailSHA,
	}
	budget := newCodexPollBudget()

	// Verify [FenceOffset, BoundaryEndOff) content digests (never mtime).
	if ref.Path != "" && len(drain.RangeChunkEnds) > 0 {
		if !codexVerifyRangeChunks(ref.Path, expectedFileID, drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs) {
			// If B2 already published fallbacks relying on BoundaryEndOff,
			// mutating [FenceOffset, BoundaryEndOff) invalidates relied-upon
			// proof -> trigger rewrite (IncarnationSeq += 1, P2-R10c).
			if drain.B2Published || messages.ReliedRange != nil {
				return fenceCoord, true, false, true
			}
			// Preserve ACKed B1 canonical progress for [FenceOffset,
			// CanonDrainOffset) if that prefix is still intact (P1-R9b)!
			if drain.CanonAcked && drain.CanonDrainOffset > drain.FenceOffset &&
				len(drain.CanonChunkEnds) > 0 &&
				codexVerifyRangeChunks(ref.Path, expectedFileID, drain.FenceOffset, drain.CanonChunkEnds, drain.CanonChunkSHAs) {
				messages.B1Ack = &codexB1AckProgress{
					TurnKey:          drain.TurnKey,
					FileID:           drain.FileID,
					FenceOffset:      drain.FenceOffset,
					CanonDrainOffset: drain.CanonDrainOffset,
					CanonPrefixSHA:   drain.CanonDrainPrefix,
					CanonTailSHA:     drain.CanonDrainTail,
					ChunkEnds:        append([]int64(nil), drain.CanonChunkEnds...),
					ChunkSHAs:        append([]string(nil), drain.CanonChunkSHAs...),
					LastTimeNano:     drain.LastTimeUnixNano,
					HasLastTime:      drain.HasLastTime,
					ModelOffset:      drain.ModelOffset,
					HasModelOffset:   drain.HasModelOffset,
					Foreign:          drain.Foreign,
					OwnSessionKey:    drain.OwnSessionKey,
					MetaOffset:       drain.MetaOffset,
					HasMetaOffset:    drain.HasMetaOffset,
				}
			}
			messages.clearClosedDrain()
			messages.clearResolution()
			fenceCoord.probeMore = false
			return fenceCoord, true, false, false
		}
	}

	inMemoryWindow := len(records) > 0 &&
		records[0].Offset <= drain.FenceOffset &&
		records[len(records)-1].EndOffset >= drain.BoundaryOffset

	// Track B1's discovered event_msg records in memory when B1 completes the
	// entire turn with ZERO canonicals and <= codexClosedDrainMaxBatch events,
	// so a single-page turn with 0 canonicals (e.g. 1 event + 2,047 no-ops)
	// completes B1+B2 in ONE pass without rescanning 2,048 records twice!
	var b1ZeroCanonEvents []codexChunkEvent
	b1EventsCapped := false
	b1ObservedCanon := drain.CanonAcked

	scanRange := func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record) bool) (ok bool, hitBudget bool) {
		if ref.Path == "" || inMemoryWindow {
			for i := startIdx; i < len(records); i++ {
				rec := records[i]
				if rec.Offset < startOff {
					continue
				}
				if endOff > 0 && rec.Offset >= endOff {
					break
				}
				if !budget.spendRecord(rec.EndOffset - rec.Offset) {
					return true, true
				}
				if !visit(rec) {
					return true, false
				}
				if budget.exhausted {
					return true, true
				}
			}
			return true, false
		}
		curOff := startOff
		curPre := fromPre
		curTail := fromTail
		for curOff < endOff {
			if budget.recordsLeft <= 0 || budget.bytesLeft <= 0 {
				budget.exhausted = true
				return true, true
			}
			res, err := collector.ProbeJSONLPageBounded(
				ctx, ref.Path, expectedFileID,
				curOff, endOff, curPre, curTail,
				budget.bytesLeft, budget.recordsLeft,
				func(rec collector.Record) bool {
					if !budget.spendRecord(rec.EndOffset - rec.Offset) {
						return false
					}
					return visit(rec)
				},
			)
			if err != nil || res.Rewritten {
				return false, false
			}
			if budget.exhausted {
				return true, true
			}
			if res.Stopped || res.NextOffset <= curOff {
				return true, false
			}
			curOff = res.NextOffset
			curPre = res.PrefixSHA256
			curTail = res.TailSHA256
			if !res.More {
				break
			}
		}
		return true, false
	}

	stampDrainDraft := func(draft collector.TurnDraft) {
		draft.SourceOffsetEnd = fenceCoord.offsetEnd
		draft.SourcePrefixSHA256 = fenceCoord.prefixSHA
		draft.SourceTailSHA256 = fenceCoord.tailSHA
		draft.RecordContinuation = encodeContinuation(currentCont())
		draft.DeferredCheckpoint = true
		*drafts = append(*drafts, draft)
	}

	if drain.Phase == codexDrainPhaseCanonicals {
		b1Stop, b1Aborted, b1Done := codexRunClosedTurnDrainB1(
			ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
			tools, messages, *turnKey,
			ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
			drafts, currentCont,
			&b1ZeroCanonEvents, &b1EventsCapped, &b1ObservedCanon,
		)
		if b1Aborted || !b1Done {
			return b1Stop, b1Aborted, false, false
		}
		// Fast single-pass completion when B1 scanned the ENTIRE turn from
		// FenceOffset to BoundaryOffset with ZERO canonicals and <= 100 events:
		// we already have every event in b1ZeroCanonEvents and proved postCanon==0!
		if drain.B1ZeroCanonicals && !b1EventsCapped && len(*drafts)+len(b1ZeroCanonEvents) <= codexClosedDrainMaxBatch {
			seen := make(map[string]int, len(b1ZeroCanonEvents))
			for _, ev := range b1ZeroCanonEvents {
				seen[ev.pairKey]++
				preCanon := 0
				if cnt, exists := messages.Values[ev.pairKey]; exists && cnt.Canonical > 0 {
					preCanon = cnt.Canonical
				}
				if seen[ev.pairKey] <= preCanon {
					continue
				}
				if !drain.B2Published {
					drain.B2Published = true
					if ref.Path != "" && len(drain.RangeChunkEnds) > 0 {
						messages.ReliedRange = &codexReliedRange{
							FileID:      drain.FileID,
							StartOffset: drain.FenceOffset,
							EndOffset:   drain.BoundaryEndOff,
							ChunkEnds:   append([]int64(nil), drain.RangeChunkEnds...),
							ChunkSHAs:   append([]string(nil), drain.RangeChunkSHAs...),
						}
					}
				}
				stampDrainDraft(collector.TurnDraft{
					Role:           ev.role,
					Model:          ev.model,
					Content:        ev.text,
					NativeSeedHint: ev.foreign,
					OccurredAt:     ev.occurredAt,
				})
			}
			endTime := codexDecodeTime(drain.LastTimeUnixNano, drain.HasLastTime)
			if len(b1ZeroCanonEvents) > 0 {
				endTime = b1ZeroCanonEvents[len(b1ZeroCanonEvents)-1].occurredAt
			}
			return codexFinishClosedTurnDrain(
				ref, expectedFileID, drain, fenceCoord, messages, session,
				turnKey, turnSeq, ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
				endTime, drafts, currentCont,
			), false, true, false
		}
		// B1 finished BoundaryOffset: if batch cap or poll budget was reached,
		// pause cleanly and run B2 on the next poll.
		if len(*drafts) >= codexClosedDrainMaxBatch || budget.exhausted {
			return b1Stop, false, false, false
		}
	}
	stop, b2Aborted, b2Done := codexRunClosedTurnDrainB2(
		ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
		messages, session, turnKey, turnSeq,
		ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
		drafts, currentCont, budget,
	)
	return stop, b2Aborted, b2Done, false
}

func codexRunClosedTurnDrainB1(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	scanRange func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record) bool) (bool, bool),
	stampDrainDraft func(collector.TurnDraft),
	tools *toolLedger,
	messages *messageLedger,
	turnKey string,
	ownSessionKey *string,
	foreign *bool,
	modelOffset *int64,
	hasModelOffset *bool,
	model *string,
	lastTime *time.Time,
	drafts *[]collector.TurnDraft,
	currentCont func() codexContinuation,
	b1Events *[]codexChunkEvent,
	b1EventsCapped *bool,
	b1ObservedCanon *bool,
) (stop codexCheckpointCoord, aborted bool, phaseDone bool) {
	startedAtFence := drain.SubOffset == drain.FenceOffset
	if !startedAtFence {
		*b1EventsCapped = true
	}
	curTime := codexDecodeTime(drain.LastTimeUnixNano, drain.HasLastTime)
	curModelOff := drain.ModelOffset
	curHasModel := drain.HasModelOffset
	curModel := *model
	if curHasModel && ref.Path != "" {
		if m := reconstructCodexModel(ref.Path, curModelOff, expectedFileID); m != "" {
			curModel = m
		}
	}
	curForeign := drain.Foreign
	curOwnKey := drain.OwnSessionKey
	if curOwnKey == "" {
		curOwnKey = *ownSessionKey
	}

	emitted := 0
	reachedCap := false
	ok, hitBudget := scanRange(
		drain.SubPrefixSHA, drain.SubTailSHA,
		drain.SubOffset, drain.BoundaryOffset,
		func(rec collector.Record) bool {
			if emitted >= codexClosedDrainMaxBatch {
				reachedCap = true
				return false
			}
			object, ok := decodeObject(rec.Line)
			if !ok {
				drain.SubOffset = rec.EndOffset
				drain.SubPrefixSHA = rec.PrefixSHA256
				drain.SubTailSHA = rec.TailSHA256
				return true
			}
			occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
			if occurredAt.IsZero() {
				occurredAt = curTime
			} else {
				curTime = occurredAt
			}
			drain.SubOffset = rec.EndOffset
			drain.SubPrefixSHA = rec.PrefixSHA256
			drain.SubTailSHA = rec.TailSHA256
			drain.LastTimeUnixNano, drain.HasLastTime = codexEncodeTime(curTime)

			switch fieldString(object, "type") {
			case "event_msg":
				if !*b1ObservedCanon && !*b1EventsCapped {
					if pairKey, roleStr, text, isEv := codexEventMirrorKey(object, turnKey); isEv {
						if len(*b1Events) >= codexClosedDrainMaxBatch {
							*b1EventsCapped = true
							*b1Events = nil
						} else if resolved, okRole := roleOf(roleStr); okRole {
							*b1Events = append(*b1Events, codexChunkEvent{
								pairKey:    pairKey,
								role:       resolved,
								text:       text,
								occurredAt: occurredAt,
								model:      curModel,
								foreign:    curForeign,
								offset:     rec.Offset,
								endOffset:  rec.EndOffset,
								prefixSHA:  rec.PrefixSHA256,
								tailSHA:    rec.TailSHA256,
							})
						}
					}
				}
			case "session_meta":
				// Isolate session_meta (GitBranch etc.) until final boundary
				// commit (P2-R10e): record only its offset here.
				payload := nested(object, "payload")
				if id := fieldString(payload, "id"); id != "" {
					key := opaqueKey("session", id)
					if curOwnKey == "" {
						curOwnKey = key
					}
					curForeign = curOwnKey != key
					drain.OwnSessionKey = curOwnKey
					drain.Foreign = curForeign
				}
				if git := nested(payload, "git"); git != nil && fieldString(git, "branch") != "" {
					drain.MetaOffset = rec.Offset
					drain.HasMetaOffset = true
				}
			case "turn_context":
				payload := nested(object, "payload")
				if value := fieldString(payload, "model"); value != "" {
					curModel = value
					curModelOff = rec.Offset
					curHasModel = true
					drain.ModelOffset = curModelOff
					drain.HasModelOffset = true
				}
			case "compacted", "compaction":
				payload := nested(object, "payload")
				content := fieldString(payload, "message")
				if content == "" {
					content = fieldString(payload, "summary")
				}
				drain.CanonDrainOffset = rec.EndOffset
				drain.CanonDrainPrefix = rec.PrefixSHA256
				drain.CanonDrainTail = rec.TailSHA256
				drain.CanonAcked = true
				emitted++
				stampDrainDraft(collector.TurnDraft{
					NativeEntryID:  fieldString(payload, "id"),
					Role:           collector.RoleCompaction,
					Content:        content,
					NativeSeedHint: curForeign,
					OccurredAt:     occurredAt,
				})
			case "response_item":
				payload := nested(object, "payload")
				if payload == nil {
					return true
				}
				entryID := fieldString(payload, "id")
				switch fieldString(payload, "type") {
				case "message":
					role := fieldString(payload, "role")
					if role != "user" && role != "assistant" {
						return true
					}
					text := contentText(fieldRaw(payload, "content"))
					if strings.TrimSpace(text) == "" {
						return true
					}
					*b1ObservedCanon = true
					*b1Events = nil
					pairKey := codexMirrorKey(turnKey, role, text)
					if messages.consumeEventCredit(turnKey, pairKey) {
						drain.CanonDrainOffset = rec.EndOffset
						drain.CanonDrainPrefix = rec.PrefixSHA256
						drain.CanonDrainTail = rec.TailSHA256
						drain.CanonAcked = true
						return true
					}
					_, _ = messages.consumePending(pairKey)
					resolved, ok := roleOf(role)
					if !ok {
						return true
					}
					drain.CanonDrainOffset = rec.EndOffset
					drain.CanonDrainPrefix = rec.PrefixSHA256
					drain.CanonDrainTail = rec.TailSHA256
					drain.CanonAcked = true
					emitted++
					stampDrainDraft(collector.TurnDraft{
						NativeEntryID:  entryID,
						Role:           resolved,
						Model:          curModel,
						Content:        text,
						NativeSeedHint: curForeign,
						OccurredAt:     occurredAt,
					})
				case "function_call", "custom_tool_call", "local_shell_call":
					payloadType := fieldString(payload, "type")
					name := fieldString(payload, "name")
					callID := fieldString(payload, "call_id")
					if callID == "" {
						callID = entryID
					}
					callInfo, structured, contentStr := parseCodexToolCall(payloadType, name, payload)
					tools.record(callID, rec, callInfo)
					drain.CanonDrainOffset = rec.EndOffset
					drain.CanonDrainPrefix = rec.PrefixSHA256
					drain.CanonDrainTail = rec.TailSHA256
					drain.CanonAcked = true
					emitted++
					stampDrainDraft(collector.TurnDraft{
						NativeEntryID:     callID,
						Role:              collector.RoleToolCall,
						Model:             curModel,
						ToolName:          callInfo.Name,
						ToolClass:         callInfo.Class,
						Content:           contentStr,
						StructuredPayload: structured,
						FilesTouched:      targetPaths(callInfo.Targets),
						ToolTargets:       callInfo.Targets,
						TargetOverflow:    callInfo.Overflow,
						NativeSeedHint:    curForeign,
						OccurredAt:        occurredAt,
					})
				case "function_call_output", "custom_tool_call_output":
					callID := fieldString(payload, "call_id")
					info, resolved := tools.resolve(callID, true, ref.Path, expectedFileID, reconstructCodexCall)
					class := collector.ToolClassOther
					if resolved {
						class = info.Class
					}
					content, structuredOut := decodeStructuredOrText(fieldRaw(payload, "output"))
					drain.CanonDrainOffset = rec.EndOffset
					drain.CanonDrainPrefix = rec.PrefixSHA256
					drain.CanonDrainTail = rec.TailSHA256
					drain.CanonAcked = true
					emitted++
					stampDrainDraft(collector.TurnDraft{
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
						NativeSeedHint:    curForeign,
						OccurredAt:        occurredAt,
					})
				}
			}
			return true
		},
	)
	if !ok {
		messages.clearClosedDrain()
		fenceCoord.probeMore = false
		return fenceCoord, true, false
	}
	// Compute exact content digests of [FenceOffset, CanonDrainOffset) and
	// refresh the final draft's RecordContinuation so even partial-batch ACKs
	// inside a single delta preserve CanonChunkEnds/CanonChunkSHAs (P1-R9b).
	if drain.CanonAcked && drain.CanonDrainOffset > drain.FenceOffset && ref.Path != "" {
		if cEnds, cSHAs, okHash := codexHashRangeChunks(ref.Path, expectedFileID, drain.FenceOffset, drain.CanonDrainOffset); okHash {
			drain.CanonChunkEnds = cEnds
			drain.CanonChunkSHAs = cSHAs
			if len(*drafts) > 0 {
				(*drafts)[len(*drafts)-1].RecordContinuation = encodeContinuation(currentCont())
			}
		}
	}
	if reachedCap || (hitBudget && drain.SubOffset < drain.BoundaryOffset) {
		fenceCoord.probeMore = true
		return fenceCoord, false, false
	}
	// B1 reached BoundaryOffset: save B1's final model/foreign/ownSession
	// inside drain (applied at final boundary commit) and transition to B2
	// starting back at FenceOffset with fence-entry metadata restored.
	drain.Phase = codexDrainPhaseFallbacks
	drain.B1ZeroCanonicals = startedAtFence && !*b1ObservedCanon
	drain.SubOffset = drain.FenceOffset
	drain.SubPrefixSHA = drain.FencePrefixSHA
	drain.SubTailSHA = drain.FenceTailSHA
	drain.LastTimeUnixNano = drain.FenceLastTimeNano
	drain.HasLastTime = drain.FenceHasLastTime
	drain.ModelOffset = drain.FenceModelOffset
	drain.HasModelOffset = drain.FenceHasModel
	drain.Foreign = drain.FenceForeign
	drain.OwnSessionKey = drain.FenceOwnSession
	drain.Chunk = nil
	fenceCoord.probeMore = true
	return fenceCoord, false, true
}

func codexRunClosedTurnDrainB2(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	scanRange func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record) bool) (bool, bool),
	stampDrainDraft func(collector.TurnDraft),
	messages *messageLedger,
	session *collector.CollectedSession,
	turnKey *string,
	turnSeq *int,
	ownSessionKey *string,
	foreign *bool,
	modelOffset *int64,
	hasModelOffset *bool,
	model *string,
	lastTime *time.Time,
	drafts *[]collector.TurnDraft,
	currentCont func() codexContinuation,
	budget *codexPollBudget,
) (codexCheckpointCoord, bool, bool) {
	closedTurnKey := *turnKey
	curTime := codexDecodeTime(drain.LastTimeUnixNano, drain.HasLastTime)
	curModelOff := drain.ModelOffset
	curHasModel := drain.HasModelOffset
	curModel := *model
	if curHasModel && ref.Path != "" {
		if m := reconstructCodexModel(ref.Path, curModelOff, expectedFileID); m != "" {
			curModel = m
		}
	}
	curForeign := drain.Foreign
	curOwnKey := drain.OwnSessionKey
	if curOwnKey == "" {
		curOwnKey = *ownSessionKey
	}

	chunkEndTime := curTime
	emittedInB2 := 0
	for {
		var chunk []codexChunkEvent
		var chunkKeys map[string]struct{}
		var prog *codexDrainChunkProgress

		if drain.Chunk != nil {
			// Resume an in-progress B2 chunk whose counting scan previously
			// hit the per-poll work budget (P2-R10b).
			prog = drain.Chunk
			if prog.PriorEventCnt == nil {
				prog.PriorEventCnt = make(map[string]int, len(prog.EventKeys))
			}
			if prog.PostCanonCnt == nil {
				prog.PostCanonCnt = make(map[string]int, len(prog.EventKeys))
			}
			chunkKeys = make(map[string]struct{}, len(prog.EventKeys))
			for _, k := range prog.EventKeys {
				chunkKeys[k] = struct{}{}
			}
			chunkEndTime = codexDecodeTime(prog.ChunkEndTimeNS, prog.HasChunkEndTS)
			curModelOff = prog.ChunkModelOff
			curHasModel = prog.ChunkHasModel
			curForeign = prog.ChunkForeign
			curOwnKey = prog.ChunkOwnKey
		} else {
			chunk = make([]codexChunkEvent, 0, codexClosedDrainB2ChunkEvents)
			chunkKeys = make(map[string]struct{}, 32)
			chunkStoppedEarly := false
			chunkStartOff := drain.SubOffset
			chunkEndOff := drain.SubOffset
			chunkEndPre := drain.SubPrefixSHA
			chunkEndTail := drain.SubTailSHA
			chunkEndTime = curTime

			ok, hitBudget := scanRange(
				drain.SubPrefixSHA, drain.SubTailSHA,
				drain.SubOffset, drain.BoundaryOffset,
				func(rec collector.Record) bool {
					object, ok := decodeObject(rec.Line)
					if !ok {
						chunkEndOff = rec.EndOffset
						chunkEndPre = rec.PrefixSHA256
						chunkEndTail = rec.TailSHA256
						return true
					}
					occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
					if occurredAt.IsZero() {
						occurredAt = curTime
					} else {
						curTime = occurredAt
					}
					switch fieldString(object, "type") {
					case "session_meta":
						payload := nested(object, "payload")
						if id := fieldString(payload, "id"); id != "" {
							key := opaqueKey("session", id)
							if curOwnKey == "" {
								curOwnKey = key
							}
							curForeign = curOwnKey != key
						}
					case "turn_context":
						payload := nested(object, "payload")
						if value := fieldString(payload, "model"); value != "" {
							curModel = value
							curModelOff = rec.Offset
							curHasModel = true
						}
					}
					pairKey, roleStr, text, isEv := codexEventMirrorKey(object, closedTurnKey)
					if isEv {
						_, keyExists := chunkKeys[pairKey]
						if len(chunk) >= codexClosedDrainB2ChunkEvents || (!keyExists && len(chunkKeys) >= codexClosedDrainChunkCap) {
							chunkStoppedEarly = true
							return false
						}
						resolved, validRole := roleOf(roleStr)
						if validRole {
							chunkKeys[pairKey] = struct{}{}
							chunk = append(chunk, codexChunkEvent{
								pairKey:    pairKey,
								role:       resolved,
								text:       text,
								occurredAt: occurredAt,
								model:      curModel,
								foreign:    curForeign,
								offset:     rec.Offset,
								endOffset:  rec.EndOffset,
								prefixSHA:  rec.PrefixSHA256,
								tailSHA:    rec.TailSHA256,
							})
						}
					}
					chunkEndOff = rec.EndOffset
					chunkEndPre = rec.PrefixSHA256
					chunkEndTail = rec.TailSHA256
					chunkEndTime = curTime
					return true
				},
			)
			if !ok {
				messages.clearClosedDrain()
				fenceCoord.probeMore = false
				return fenceCoord, true, false
			}
			if hitBudget && chunkEndOff < drain.BoundaryOffset {
				chunkStoppedEarly = true
			}

			if len(chunk) == 0 {
				if chunkStoppedEarly {
					drain.SubOffset = chunkEndOff
					drain.SubPrefixSHA = chunkEndPre
					drain.SubTailSHA = chunkEndTail
					drain.LastTimeUnixNano, drain.HasLastTime = codexEncodeTime(chunkEndTime)
					drain.ModelOffset = curModelOff
					drain.HasModelOffset = curHasModel
					drain.Foreign = curForeign
					drain.OwnSessionKey = curOwnKey
					fenceCoord.probeMore = true
					return fenceCoord, false, false
				}
				break
			}

			endNS, hasEndTS := codexEncodeTime(chunkEndTime)
			evOffs := make([]int64, len(chunk))
			evKeys := make([]string, len(chunk))
			for i, ev := range chunk {
				evOffs[i] = ev.offset
				evKeys[i] = ev.pairKey
			}
			prog = &codexDrainChunkProgress{
				ChunkStartOff:  chunkStartOff,
				ChunkEndOff:    chunkEndOff,
				ChunkEndPrefix: chunkEndPre,
				ChunkEndTail:   chunkEndTail,
				ChunkEndTimeNS: endNS,
				HasChunkEndTS:  hasEndTS,
				ChunkStopped:   chunkStoppedEarly,
				ChunkModelOff:  curModelOff,
				ChunkHasModel:  curHasModel,
				ChunkForeign:   curForeign,
				ChunkOwnKey:    curOwnKey,
				EventOffsets:   evOffs,
				EventKeys:      evKeys,
				ScanOffset:     drain.FenceOffset,
				ScanPrefix:     drain.FencePrefixSHA,
				ScanTail:       drain.FenceTailSHA,
				PriorEventCnt:  make(map[string]int, len(chunkKeys)),
				PostCanonCnt:   make(map[string]int, len(chunkKeys)),
			}
			drain.Chunk = prog
		}

		// Strictly O(len(chunkKeys)) <= 256 map counting scan, bounded by the
		// per-poll record/byte budget (P2-R10b).
		// Note: When ChunkStartOff == FenceOffset (the first chunk of B2),
		// priorEventCount is guaranteed empty (no records < FenceOffset exist),
		// and in general canonical mirrors only appear starting at B1's first
		// canonical offset if tracked, so scanning only [ScanOffset,
		// BoundaryOffset) stays strictly bounded.
		okScan, hitBudget := scanRange(
			prog.ScanPrefix, prog.ScanTail,
			prog.ScanOffset, drain.BoundaryOffset,
			func(rec collector.Record) bool {
				prog.ScanOffset = rec.EndOffset
				prog.ScanPrefix = rec.PrefixSHA256
				prog.ScanTail = rec.TailSHA256
				object, ok := decodeObject(rec.Line)
				if !ok {
					return true
				}
				if rec.Offset < prog.ChunkStartOff {
					if evKey, _, _, isEv := codexEventMirrorKey(object, closedTurnKey); isEv {
						if _, wanted := chunkKeys[evKey]; wanted {
							prog.PriorEventCnt[evKey]++
						}
					}
				}
				if cKey, isCanon := codexCanonicalMirrorKey(object, closedTurnKey); isCanon {
					if _, wanted := chunkKeys[cKey]; wanted {
						prog.PostCanonCnt[cKey]++
					}
				}
				return true
			},
		)
		if !okScan {
			messages.clearClosedDrain()
			fenceCoord.probeMore = false
			return fenceCoord, true, false
		}
		if hitBudget && prog.ScanOffset < drain.BoundaryOffset {
			// Pause mid-chunk counting and resume on next poll!
			fenceCoord.probeMore = true
			return fenceCoord, false, false
		}

		// Counting complete for this chunk! Reconstruct chunk drafts if resumed
		// from a prior poll where chunk was nil.
		if len(chunk) == 0 && len(prog.EventOffsets) > 0 {
			var reconErr bool
			chunk, reconErr = codexReconstructB2Chunk(
				ref.Path, expectedFileID, drain, closedTurnKey, prog,
			)
			if reconErr {
				messages.clearClosedDrain()
				fenceCoord.probeMore = false
				return fenceCoord, true, false
			}
		}

		seenInChunk := make(map[string]int, len(chunkKeys))
		for i := range chunk {
			ev := &chunk[i]
			seenInChunk[ev.pairKey]++
			ev.ordinal = prog.PriorEventCnt[ev.pairKey] + seenInChunk[ev.pairKey]
		}

		for _, ev := range chunk {
			if emittedInB2 >= codexClosedDrainMaxBatch {
				prog.ChunkStopped = true
				prog.ChunkEndOff = drain.SubOffset
				prog.ChunkEndPrefix = drain.SubPrefixSHA
				prog.ChunkEndTail = drain.SubTailSHA
				prog.ChunkEndTimeNS = drain.LastTimeUnixNano
				prog.HasChunkEndTS = drain.HasLastTime
				break
			}
			preCanon := 0
			if cnt, exists := messages.Values[ev.pairKey]; exists && cnt.Canonical > 0 {
				preCanon = cnt.Canonical
			}
			preProof := drain.PreFenceProofs[ev.pairKey]
			postCanon := prog.PostCanonCnt[ev.pairKey]
			availCanon := preCanon
			if postCanon > preProof {
				availCanon += postCanon - preProof
			}
			drain.SubOffset = ev.endOffset
			drain.SubPrefixSHA = ev.prefixSHA
			drain.SubTailSHA = ev.tailSHA
			drain.LastTimeUnixNano, drain.HasLastTime = codexEncodeTime(ev.occurredAt)
			if ev.ordinal <= availCanon {
				continue
			}
			// Record relied-upon range BEFORE emitting the first B2 fallback so
			// any subsequent truncation/rewrite of the closing boundary triggers
			// an incarnation increment instead of duplicate emission (P2-R10c).
			if !drain.B2Published {
				drain.B2Published = true
				if ref.Path != "" && len(drain.RangeChunkEnds) > 0 {
					messages.ReliedRange = &codexReliedRange{
						FileID:      drain.FileID,
						StartOffset: drain.FenceOffset,
						EndOffset:   drain.BoundaryEndOff,
						ChunkEnds:   append([]int64(nil), drain.RangeChunkEnds...),
						ChunkSHAs:   append([]string(nil), drain.RangeChunkSHAs...),
					}
				}
			}
			emittedInB2++
			stampDrainDraft(collector.TurnDraft{
				Role:           ev.role,
				Model:          ev.model,
				Content:        ev.text,
				NativeSeedHint: ev.foreign,
				OccurredAt:     ev.occurredAt,
			})
		}

		// Chunk finished! Clear resumable chunk state and advance SubOffset.
		chunkStoppedEarly := prog.ChunkStopped
		drain.SubOffset = prog.ChunkEndOff
		drain.SubPrefixSHA = prog.ChunkEndPrefix
		drain.SubTailSHA = prog.ChunkEndTail
		drain.LastTimeUnixNano = prog.ChunkEndTimeNS
		drain.HasLastTime = prog.HasChunkEndTS
		drain.ModelOffset = prog.ChunkModelOff
		drain.HasModelOffset = prog.ChunkHasModel
		drain.Foreign = prog.ChunkForeign
		drain.OwnSessionKey = prog.ChunkOwnKey
		drain.Chunk = nil

		if chunkStoppedEarly {
			// Return More=true on emitted turns OR exhausted poll budget so
			// fully mirrored chunks never cause unbounded work in one poll!
			if emittedInB2 > 0 || len(*drafts) >= codexClosedDrainMaxBatch || budget.exhausted {
				fenceCoord.probeMore = true
				return fenceCoord, false, false
			}
			continue
		}
		break
	}

	// B2 finished BoundaryOffset! Flush any pre-fence PendingQueue entries not
	// matched by any canonical during B1, apply deferred suffix metadata
	// (P2-R10e), clear drain/B1Ack/ReliedRange, and atomically commit at
	// BoundaryEndOff.
	return codexFinishClosedTurnDrain(
		ref, expectedFileID, drain, fenceCoord, messages, session,
		turnKey, turnSeq, ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
		chunkEndTime, drafts, currentCont,
	), false, true
}
