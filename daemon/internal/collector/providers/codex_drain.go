package providers

import (
	"context"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexRunClosedTurnDrainStep executes ONE strictly bounded step of the
// unified two-phase closed-turn drain within [drain.FenceOffset, drain.BoundaryOffset):
//
//   - Verifies [FenceOffset, BoundaryEndOff) by content digests within the
//     single shared pollBudget (never mtime, P2-R9e, P2-R10b).
//     If mutated after B1 ACKed canonicals through CanonDrainOffset, preserves
//     B1Ack (including its immutable PreFenceProofs snapshot, P1-R12a) for
//     [FenceOffset, CanonDrainOffset) when that prefix is still content-intact
//     so already-ACKed canonicals are NEVER replayed (P1-R9b).
//   - Main cursor offset stays at FenceOffset until B2 completes BoundaryOffset;
//     every stamped drain draft carries its own RecordSession snapshot so suffix
//     session_meta never leaks into earlier gzip-split wire batches (P2-R10e).
//   - ONE unified B2 drain path (no separate zero-canonical fast path!): every
//     stamped fallback advances SubOffset and exact per-draft continuation so
//     gzip-split intermediate ACKs never replay accepted fallbacks (P1-R12b).
//   - LastConsumedTime tracks the latest nonzero timestamp on ANY consumed
//     record separately from emitted event timestamps (P2-R12c).
//   - Once B2 publishes its first fallback, ReliedRange records content digests
//     of [FenceOffset, BoundaryEndOff) so any later truncation/replacement of
//     the closing boundary triggers a rewrite (IncarnationSeq += 1, P2-R10c).
func codexRunClosedTurnDrainStep(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	records []collector.Record,
	startIdx int,
	scanStartOffset int64,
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
	budget *codexPollBudget,
	skipRangeVerify bool,
) (stopCoord codexCheckpointCoord, aborted bool, completed bool, rewritten bool) {
	drain := messages.ClosedDrain
	fenceCoord := codexCheckpointCoord{
		offsetEnd: drain.FenceOffset,
		prefixSHA: drain.FencePrefixSHA,
		tailSHA:   drain.FenceTailSHA,
	}
	if budget == nil {
		budget = newCodexPollBudget()
	}

	// Snapshot session metadata at fence entry so every drain draft stamps
	// the pre-boundary session metadata (NEVER leaking deferred suffix
	// session_meta into earlier gzip-split wire batches, P2-R10e).
	var fenceSessionSnap *collector.CollectedSession
	if session != nil {
		copied := *session
		fenceSessionSnap = &copied
	}

	// P2-R14b: inMemoryWindow is true ONLY when the already-read in-memory
	// scan page covers [FenceOffset, BoundaryOffset) cleanly (including when
	// leading blank line(s) sit between FenceOffset and records[startIdx].Offset,
	// because scanStartOffset <= FenceOffset guarantees records contains ALL
	// non-blank records in [FenceOffset, BoundaryOffset) from that exact
	// verified scan generation!). If we cannot serve from memory, we MUST
	// verify [FenceOffset, BoundaryEndOff) on disk BEFORE reading or emitting
	// any record so a fresh open can NEVER publish mixed-generation payloads!
	inMemoryWindow := len(records) > 0 &&
		scanStartOffset <= drain.FenceOffset &&
		records[len(records)-1].EndOffset >= drain.BoundaryOffset

	needRangeVerify := !skipRangeVerify || (ref.Path != "" && !inMemoryWindow)
	if needRangeVerify && ref.Path != "" && len(drain.RangeChunkEnds) > 0 {
		switch codexVerifyClosedDrainRange(ctx, ref, expectedFileID, drain, messages, budget) {
		case codexDrainVerifyYield:
			fenceCoord.probeMore = true
			return fenceCoord, false, false, false
		case codexDrainVerifyRewrite:
			return fenceCoord, true, false, true
		case codexDrainVerifyAbort:
			fenceCoord.probeMore = false
			return fenceCoord, true, false, false
		}
	}

	scanRange := codexMakeDrainScanner(
		ctx, ref, expectedFileID, drain, records, startIdx, scanStartOffset, inMemoryWindow, budget,
	)

	stampDrainDraft := func(draft collector.TurnDraft) {
		draft.SourceOffsetEnd = fenceCoord.offsetEnd
		draft.SourcePrefixSHA256 = fenceCoord.prefixSHA
		draft.SourceTailSHA256 = fenceCoord.tailSHA
		draft.RecordContinuation = encodeContinuation(currentCont())
		if fenceSessionSnap != nil {
			copied := *fenceSessionSnap
			draft.RecordSession = &copied
		}
		draft.DeferredCheckpoint = true
		*drafts = append(*drafts, draft)
	}

	if drain.Phase == codexDrainPhaseCanonicals {
		var b1ZeroCanonEvents []codexChunkEvent
		b1EventsCapped := drain.SubOffset != drain.FenceOffset
		b1ObservedCanon := drain.CanonAcked
		b1Stop, b1Aborted, b1Mismatch, b1Done := codexRunClosedTurnDrainB1(
			ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
			tools, messages, *turnKey,
			ownSessionKey, model,
			drafts,
			&b1ZeroCanonEvents, &b1EventsCapped, &b1ObservedCanon,
			budget,
		)
		if b1Mismatch {
			switch codexHandleDrainRangeMismatch(ctx, ref, expectedFileID, drain, messages, budget) {
			case codexDrainVerifyYield:
				fenceCoord.probeMore = true
				return fenceCoord, false, false, false
			case codexDrainVerifyRewrite:
				return fenceCoord, true, false, true
			default:
				fenceCoord.probeMore = false
				return fenceCoord, true, false, false
			}
		}
		if b1Aborted || !b1Done {
			return b1Stop, b1Aborted, false, false
		}
		// If B1 scanned the ENTIRE turn [FenceOffset, BoundaryOffset) in this
		// single pass with ZERO canonicals and <= codexClosedDrainMaxBatch
		// events, feed those already-scanned events directly into the SAME
		// unified B2 emission path (zero extra scan cost, exact per-draft
		// SubOffset & continuation watermarks, LastConsumedTime preserved!).
		if !b1ObservedCanon && !b1EventsCapped && len(*drafts)+len(b1ZeroCanonEvents) <= codexClosedDrainMaxBatch {
			stop, b2Aborted, b2Mismatch, b2Done := codexRunClosedTurnDrainB2(
				ctx, ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
				messages, session, turnKey, turnSeq,
				ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
				drafts, currentCont, budget, b1ZeroCanonEvents,
			)
			if b2Mismatch {
				switch codexHandleDrainRangeMismatch(ctx, ref, expectedFileID, drain, messages, budget) {
				case codexDrainVerifyYield:
					fenceCoord.probeMore = true
					return fenceCoord, false, false, false
				case codexDrainVerifyRewrite:
					return fenceCoord, true, false, true
				default:
					fenceCoord.probeMore = false
					return fenceCoord, true, false, false
				}
			}
			return stop, b2Aborted, b2Done, false
		}
	}
	// P2-R15b: Never replenish pollBudget mid-poll; yield with More=true once
	// drafts reach batch cap or budget is exhausted.
	if len(*drafts) >= codexClosedDrainMaxBatch || budget.exhausted {
		fenceCoord.probeMore = true
		return fenceCoord, false, false, false
	}
	// ONE unified B2 drain path handles both zero-canonical and mixed turns
	// cleanly with exact per-draft SubOffset & continuation watermarks (P1-R12b).
	stop, b2Aborted, b2Mismatch, b2Done := codexRunClosedTurnDrainB2(
		ctx, ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
		messages, session, turnKey, turnSeq,
		ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
		drafts, currentCont, budget, nil,
	)
	if b2Mismatch {
		switch codexHandleDrainRangeMismatch(ctx, ref, expectedFileID, drain, messages, budget) {
		case codexDrainVerifyYield:
			fenceCoord.probeMore = true
			return fenceCoord, false, false, false
		case codexDrainVerifyRewrite:
			return fenceCoord, true, false, true
		default:
			fenceCoord.probeMore = false
			return fenceCoord, true, false, false
		}
	}
	return stop, b2Aborted, b2Done, false
}

func codexRunClosedTurnDrainB1(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	scanRange func(
		fromPre, fromTail string,
		startOff, endOff int64,
		visit func(collector.Record, int64) bool,
		onAdvance func(codexDrainScanAdvance),
	) codexDrainScanOutcome,
	stampDrainDraft func(collector.TurnDraft),
	tools *toolLedger,
	messages *messageLedger,
	turnKey string,
	ownSessionKey *string,
	model *string,
	drafts *[]collector.TurnDraft,
	b1Events *[]codexChunkEvent,
	b1EventsCapped *bool,
	b1ObservedCanon *bool,
	budget *codexPollBudget,
) (stop codexCheckpointCoord, aborted bool, mismatch bool, phaseDone bool) {
	curTime := codexDecodeTime(drain.LastTimeUnixNano, drain.HasLastTime)
	curModelOff := drain.ModelOffset
	curHasModel := drain.HasModelOffset
	curModel := ""
	curModelLoaded := !curHasModel
	getCurModel := func() (string, bool) {
		if !curModelLoaded && curHasModel && ref.Path != "" {
			m, hitBud := reconstructCodexModelMode(ref.Path, curModelOff, expectedFileID, budget, true)
			if hitBud {
				return "", true
			}
			curModel = m
			curModelLoaded = true
		}
		return curModel, false
	}
	curForeign := drain.Foreign
	curOwnKey := drain.OwnSessionKey
	if curOwnKey == "" {
		curOwnKey = *ownSessionKey
	}

	// Maintain an incremental prefix SHA-256 over [FenceOffset, rec.EndOffset)
	// so EVERY stamped B1 canonical draft captures its own exact intact-prefix
	// proof in its RecordContinuation (P1-R9b)!
	prefixProof := newCodexB1PrefixProof(drain)
	proofUnavailable := false
	updateCanonProof := func(rec collector.Record) bool {
		if ref.Path != "" {
			ends, shas, okSnap := prefixProof.snapshot()
			if !okSnap {
				// P1-R14a: NEVER publish a B1 canonical checkpoint without its
				// exact [FenceOffset, rec.EndOffset) prefix proof!
				proofUnavailable = true
				return false
			}
			drain.CanonChunkEnds = ends
			drain.CanonChunkSHAs = shas
		}
		drain.CanonDrainOffset = rec.EndOffset
		drain.CanonDrainPrefix = rec.PrefixSHA256
		drain.CanonDrainTail = rec.TailSHA256
		drain.CanonAcked = true
		return true
	}

	emitted := 0
	reachedCap := false
	hitMetaBudget := false
	scanOut := scanRange(
		drain.SubPrefixSHA, drain.SubTailSHA,
		drain.SubOffset, drain.BoundaryOffset,
		func(rec collector.Record, segStart int64) bool {
			if emitted >= codexClosedDrainMaxBatch {
				reachedCap = true
				return false
			}
			subSnap := codexCaptureDrainSub(drain)
			prefixProof.feedRecord(rec, segStart)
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
				// P2-R12c: Update LastConsumedTime on EVERY consumed record
				// including unknown top-level records.
				drain.LastConsumedTimeNS, drain.HasLastConsumedTS = codexEncodeTime(occurredAt)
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
							evModel, modBud := getCurModel()
							if modBud {
								subSnap.restore(drain)
								hitMetaBudget = true
								return false
							}
							*b1Events = append(*b1Events, codexChunkEvent{
								pairKey:       pairKey,
								role:          resolved,
								text:          text,
								occurredAt:    occurredAt,
								model:         evModel,
								modelOffset:   curModelOff,
								hasModel:      curHasModel,
								foreign:       curForeign,
								ownSessionKey: curOwnKey,
								offset:        rec.Offset,
								endOffset:     rec.EndOffset,
								prefixSHA:     rec.PrefixSHA256,
								tailSHA:       rec.TailSHA256,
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
					curModelLoaded = true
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
				if !updateCanonProof(rec) {
					return false
				}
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
					msgModel, modBud := getCurModel()
					if modBud {
						subSnap.restore(drain)
						hitMetaBudget = true
						return false
					}
					*b1ObservedCanon = true
					*b1Events = nil
					pairKey := codexMirrorKey(turnKey, role, text)
					if messages.consumeEventCredit(turnKey, pairKey) {
						if !updateCanonProof(rec) {
							return false
						}
						return true
					}
					_, _ = messages.consumePending(pairKey)
					resolved, ok := roleOf(role)
					if !ok {
						return true
					}
					if !updateCanonProof(rec) {
						return false
					}
					emitted++
					stampDrainDraft(collector.TurnDraft{
						NativeEntryID:  entryID,
						Role:           resolved,
						Model:          msgModel,
						Content:        text,
						NativeSeedHint: curForeign,
						OccurredAt:     occurredAt,
					})
				case "function_call", "custom_tool_call", "local_shell_call":
					tcModel, modBud := getCurModel()
					if modBud {
						subSnap.restore(drain)
						hitMetaBudget = true
						return false
					}
					payloadType := fieldString(payload, "type")
					name := fieldString(payload, "name")
					callID := fieldString(payload, "call_id")
					if callID == "" {
						callID = entryID
					}
					callInfo, structured, contentStr := parseCodexToolCall(payloadType, name, payload)
					tools.record(callID, rec, callInfo)
					if !updateCanonProof(rec) {
						return false
					}
					emitted++
					stampDrainDraft(collector.TurnDraft{
						NativeEntryID:     callID,
						Role:              collector.RoleToolCall,
						Model:             tcModel,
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
					info, resolved, resBud := tools.resolveBudgeted(callID, true, ref.Path, expectedFileID, reconstructCodexCall, budget)
					if resBud {
						subSnap.restore(drain)
						hitMetaBudget = true
						return false
					}
					class := collector.ToolClassOther
					if resolved {
						class = info.Class
					}
					content, structuredOut := decodeStructuredOrText(fieldRaw(payload, "output"))
					if !updateCanonProof(rec) {
						return false
					}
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
		func(adv codexDrainScanAdvance) {
			// P2-R15d: Carry forward verified whitespace-only byte progress
			// and exact range digest even when a page produced zero records!
			if adv.nextOff > drain.SubOffset {
				prefixProof.feedBlankSpan(adv.segStart, adv.nextOff, adv.rangeSHA)
				drain.SubOffset = adv.nextOff
				drain.SubPrefixSHA = adv.prefixSHA
				drain.SubTailSHA = adv.tailSHA
			}
		},
	)
	if proofUnavailable {
		fenceCoord.probeMore = true
		return fenceCoord, false, false, false
	}
	if hitMetaBudget {
		codexSaveB1ProgressProof(ref.Path, drain, prefixProof)
		fenceCoord.probeMore = true
		return fenceCoord, false, false, false
	}
	if scanOut == codexDrainScanMismatch {
		return fenceCoord, false, true, false
	}
	if scanOut == codexDrainScanError {
		messages.clearClosedDrain()
		fenceCoord.probeMore = false
		return fenceCoord, true, false, false
	}
	hitBudget := scanOut == codexDrainScanBudget
	if reachedCap || (hitBudget && drain.SubOffset < drain.BoundaryOffset) {
		codexSaveB1ProgressProof(ref.Path, drain, prefixProof)
		fenceCoord.probeMore = true
		return fenceCoord, false, false, false
	}
	codexTransitionDrainB1ToB2(drain)
	fenceCoord.probeMore = true
	return fenceCoord, false, false, true
}

func codexRunClosedTurnDrainB2(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	scanRange func(
		fromPre, fromTail string,
		startOff, endOff int64,
		visit func(collector.Record, int64) bool,
		onAdvance func(codexDrainScanAdvance),
	) codexDrainScanOutcome,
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
	prefetchedZeroCanon []codexChunkEvent,
) (codexCheckpointCoord, bool, bool, bool) {
	// P1-R16a: Verify the closing boundary chunk(s) [BoundaryOffset, BoundaryEndOff)
	// on disk RIGHT NOW before B2 can publish a fallback or commit the boundary
	// checkpoint! Prevents oversized drains whose boundary is its own chunk from
	// relying on stale VerifiedRangeChunks from an earlier poll.
	closingVerifiedThisPoll := false
	ensureClosingVerified := func() (codexCheckpointCoord, bool, bool, bool, bool) {
		if closingVerifiedThisPoll || ref.Path == "" || len(drain.RangeChunkEnds) == 0 {
			closingVerifiedThisPoll = true
			return fenceCoord, false, false, false, true
		}
		switch codexVerifyDrainClosingBoundary(ctx, ref, expectedFileID, drain, budget) {
		case codexDrainVerifyYield:
			fenceCoord.probeMore = true
			return fenceCoord, false, false, false, false
		case codexDrainVerifyRewrite:
			return fenceCoord, false, true, false, false
		case codexDrainVerifyAbort:
			messages.clearClosedDrain()
			fenceCoord.probeMore = false
			return fenceCoord, true, false, false, false
		}
		closingVerifiedThisPoll = true
		return fenceCoord, false, false, false, true
	}
	if prefetchedZeroCanon != nil {
		if c, ab, mm, done, ok := ensureClosingVerified(); !ok {
			return c, ab, mm, done
		}
		codexEmitB2ChunkEvents(
			ref, drain, prefetchedZeroCanon, nil, nil,
			codexClosedDrainMaxBatch, stampDrainDraft, messages,
		)
		endTime := codexDecodeTime(drain.LastConsumedTimeNS, drain.HasLastConsumedTS)
		finCoord, finYield := codexFinishClosedTurnDrain(
			ref, expectedFileID, drain, fenceCoord, messages, session,
			turnKey, turnSeq, ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
			endTime, drafts, currentCont, budget,
		)
		if finYield {
			fenceCoord.probeMore = true
			return fenceCoord, false, false, false
		}
		return finCoord, false, false, true
	}
	closedTurnKey := *turnKey
	curTime := codexDecodeTime(drain.LastTimeUnixNano, drain.HasLastTime)
	curModelOff := drain.ModelOffset
	curHasModel := drain.HasModelOffset
	curModel := ""
	curModelLoaded := !curHasModel
	getCurModel := func() (string, bool) {
		if !curModelLoaded && curHasModel && ref.Path != "" {
			m, hitBud := reconstructCodexModelMode(ref.Path, curModelOff, expectedFileID, budget, true)
			if hitBud {
				return "", true
			}
			curModel = m
			curModelLoaded = true
		}
		return curModel, false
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
			// Resume an in-progress B2 chunk whose counting or reconstruction
			// previously hit the per-poll work budget (P2-R10b).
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
			chunkBasePre := drain.SubPrefixSHA
			chunkBaseTail := drain.SubTailSHA
			chunkBaseTS, chunkBaseHasTS := codexEncodeTime(curTime)
			chunkBaseMod, chunkBaseHasM := curModelOff, curHasModel
			chunkBaseFor, chunkBaseOwn := curForeign, curOwnKey
			chunkEndOff := drain.SubOffset
			chunkEndPre := drain.SubPrefixSHA
			chunkEndTail := drain.SubTailSHA
			chunkEndTime = curTime

			scanOut := scanRange(
				drain.SubPrefixSHA, drain.SubTailSHA,
				drain.SubOffset, drain.BoundaryOffset,
				func(rec collector.Record, _ int64) bool {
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
						drain.LastConsumedTimeNS, drain.HasLastConsumedTS = codexEncodeTime(occurredAt)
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
							curModelLoaded = true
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
							evModel, modBud := getCurModel()
							if modBud {
								chunkStoppedEarly = true
								return false
							}
							chunkKeys[pairKey] = struct{}{}
							chunk = append(chunk, codexChunkEvent{
								pairKey:       pairKey,
								role:          resolved,
								text:          text,
								occurredAt:    occurredAt,
								model:         evModel,
								modelOffset:   curModelOff,
								hasModel:      curHasModel,
								foreign:       curForeign,
								ownSessionKey: curOwnKey,
								offset:        rec.Offset,
								endOffset:     rec.EndOffset,
								prefixSHA:     rec.PrefixSHA256,
								tailSHA:       rec.TailSHA256,
							})
						}
					}
					chunkEndOff = rec.EndOffset
					chunkEndPre = rec.PrefixSHA256
					chunkEndTail = rec.TailSHA256
					chunkEndTime = curTime
					return true
				},
				func(adv codexDrainScanAdvance) {
					// P2-R15d: Advance verified byte coordinate across whitespace-only pages!
					if adv.nextOff > chunkEndOff {
						chunkEndOff = adv.nextOff
						chunkEndPre = adv.prefixSHA
						chunkEndTail = adv.tailSHA
					}
				},
			)
			if scanOut == codexDrainScanMismatch {
				return fenceCoord, false, true, false
			}
			if scanOut == codexDrainScanError {
				messages.clearClosedDrain()
				fenceCoord.probeMore = false
				return fenceCoord, true, false, false
			}
			hitBudget := scanOut == codexDrainScanBudget
			if hitBudget && chunkEndOff < drain.BoundaryOffset {
				chunkStoppedEarly = true
			}

			if len(chunk) == 0 {
				if chunkEndOff > drain.SubOffset {
					drain.SubOffset = chunkEndOff
					drain.SubPrefixSHA = chunkEndPre
					drain.SubTailSHA = chunkEndTail
					drain.LastTimeUnixNano, drain.HasLastTime = codexEncodeTime(chunkEndTime)
					drain.ModelOffset = curModelOff
					drain.HasModelOffset = curHasModel
					drain.Foreign = curForeign
					drain.OwnSessionKey = curOwnKey
				}
				if chunkStoppedEarly || chunkEndOff < drain.BoundaryOffset {
					fenceCoord.probeMore = true
					return fenceCoord, false, false, false
				}
				break
			}

			prog = codexNewB2ChunkProgress(
				drain, chunk, chunkKeys,
				chunkStartOff, chunkEndOff,
				chunkBasePre, chunkBaseTail, chunkEndPre, chunkEndTail,
				chunkEndTime, chunkStoppedEarly,
				curModelOff, curHasModel, curForeign, curOwnKey,
				chunkBaseTS, chunkBaseHasTS,
				chunkBaseMod, chunkBaseHasM, chunkBaseFor, chunkBaseOwn,
			)
			drain.Chunk = prog
		}

		// Strictly O(len(chunkKeys)) <= 256 map counting scan, bounded by the
		// unified per-poll budget (P2-R10b).
		if prog.ScanOffset < drain.BoundaryOffset {
			scanEnd := drain.BoundaryOffset
			if !drain.CanonAcked {
				// No canonicals exist in [FenceOffset, BoundaryOffset); we only
				// need PriorEventCnt over [FenceOffset, ChunkStartOff)!
				scanEnd = prog.ChunkStartOff
			}
			if prog.ScanOffset < scanEnd {
				scanOut := scanRange(
					prog.ScanPrefix, prog.ScanTail,
					prog.ScanOffset, scanEnd,
					func(rec collector.Record, _ int64) bool {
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
					func(adv codexDrainScanAdvance) {
						if adv.nextOff > prog.ScanOffset {
							prog.ScanOffset = adv.nextOff
							prog.ScanPrefix = adv.prefixSHA
							prog.ScanTail = adv.tailSHA
						}
					},
				)
				if scanOut == codexDrainScanMismatch {
					return fenceCoord, false, true, false
				}
				if scanOut == codexDrainScanError {
					messages.clearClosedDrain()
					fenceCoord.probeMore = false
					return fenceCoord, true, false, false
				}
				hitBudget := scanOut == codexDrainScanBudget
				if hitBudget && prog.ScanOffset < scanEnd {
					// Pause mid-chunk counting and resume on next poll!
					fenceCoord.probeMore = true
					return fenceCoord, false, false, false
				}
			}
			prog.ScanOffset = drain.BoundaryOffset
		}

		// Counting complete for this chunk! Reconstruct chunk drafts if resumed
		// from a prior poll where chunk was nil, strictly within shared budget!
		if len(chunk) == 0 && len(prog.EventOffsets) > 0 {
			var reconAborted, reconMismatch, reconBudget bool
			chunk, reconAborted, reconMismatch, reconBudget = codexReconstructB2Chunk(
				ctx, ref.Path, expectedFileID, drain, closedTurnKey, prog, budget,
			)
			if reconMismatch {
				return fenceCoord, false, true, false
			}
			if reconAborted {
				messages.clearClosedDrain()
				fenceCoord.probeMore = false
				return fenceCoord, true, false, false
			}
			if reconBudget {
				fenceCoord.probeMore = true
				return fenceCoord, false, false, false
			}
		}

		// Small turns (<= 2 MiB) already verified the ENTIRE range
		// [FenceOffset, BoundaryEndOff) atomically inside
		// ProbeJSONLPageVerifiedRange when scanning or reconstructing chunk!
		smallRangeVerified := ref.Path != "" && len(drain.RangeChunkEnds) > 0 &&
			drain.RangeChunkEnds[len(drain.RangeChunkEnds)-1]-drain.FenceOffset <= codexDrainPollMaxBytes
		// P1-R16a / P1-R18c: Every B2 fallback publication MUST carry a
		// CURRENT-POLL closing-boundary proof (NEVER trusting a persisted
		// ClosingVerified flag from an earlier poll!).
		//   - For small turns (<= 2 MiB), ProbeJSONLPageVerifiedRange already
		//     verified [FenceOffset, BoundaryEndOff) atomically in this poll.
		//   - For oversized (> 2 MiB) turns whose closing boundary fits in the
		//     remaining poll budget, verify the full closing boundary chunk(s)
		//     right now.
		//   - For oversized (> 2 MiB) closing boundaries that exceed the 2 MiB
		//     poll budget and therefore cannot share the 2 MiB cap with chunk
		//     reconstruction, perform an atomic SAME-POLL full-digest proof of
		//     the closing boundary chunk(s) right before publishing the batch!
		if len(chunk) > 0 && !closingVerifiedThisPoll {
			if smallRangeVerified {
				closingVerifiedThisPoll = true
			} else {
				switch codexVerifyDrainClosingBoundary(ctx, ref, expectedFileID, drain, budget) {
				case codexDrainVerifyYield:
					// Yield when the closing boundary fits in a fresh 2 MiB
					// poll alongside the chunk; when combined chunk + boundary
					// exceeds 2 MiB (e.g., an oversized >2 MiB closing boundary),
					// verify the closing boundary directly against current disk
					// bytes right before publication so no stale persisted flag
					// ever authorizes fallback output (P1-R18c).
					if budget.bytesConsumed+codexClosingBoundaryBytes(drain) <= codexDrainPollMaxBytes {
						fenceCoord.probeMore = true
						return fenceCoord, false, false, false
					}
					switch codexVerifyDrainClosingBoundaryCurrentProof(ctx, ref, expectedFileID, drain, budget) {
					case codexDrainVerifyRewrite:
						return fenceCoord, false, true, false
					case codexDrainVerifyAbort:
						messages.clearClosedDrain()
						fenceCoord.probeMore = false
						return fenceCoord, true, false, false
					}
				case codexDrainVerifyRewrite:
					return fenceCoord, false, true, false
				case codexDrainVerifyAbort:
					messages.clearClosedDrain()
					fenceCoord.probeMore = false
					return fenceCoord, true, false, false
				}
				closingVerifiedThisPoll = true
			}
		}

		nEmitted, hitCap := codexEmitB2ChunkEvents(
			ref, drain, chunk, prog.PriorEventCnt, prog.PostCanonCnt,
			codexClosedDrainMaxBatch-emittedInB2, stampDrainDraft, messages,
		)
		emittedInB2 += nEmitted
		chunkStoppedEarly := codexCompleteB2Chunk(drain, prog, hitCap)

		if chunkStoppedEarly {
			// Return More=true on emitted turns OR exhausted poll budget so
			// fully mirrored chunks never cause unbounded work in one poll!
			if emittedInB2 > 0 || len(*drafts) >= codexClosedDrainMaxBatch || budget.exhausted {
				fenceCoord.probeMore = true
				return fenceCoord, false, false, false
			}
			continue
		}
		break
	}

	// P1-R16a: Prove the closing boundary record still matches its discovery
	// proof immediately before committing the boundary checkpoint and clearing
	// the drain!
	if !closingVerifiedThisPoll {
		if ref.Path != "" && len(drain.RangeChunkEnds) > 0 &&
			drain.RangeChunkEnds[len(drain.RangeChunkEnds)-1]-drain.FenceOffset <= codexDrainPollMaxBytes &&
			drain.SubOffset >= drain.BoundaryOffset && emittedInB2 > 0 {
			// Small turn (<= 2 MiB) already verified [FenceOffset,
			// BoundaryEndOff) atomically via ProbeJSONLPageVerifiedRange when
			// scanning the chunk that just emitted in this poll!
			closingVerifiedThisPoll = true
		} else if c, ab, mm, done, ok := ensureClosingVerified(); !ok {
			return c, ab, mm, done
		}
	}

	// B2 finished BoundaryOffset! Flush any pre-fence PendingQueue entries not
	// matched by any canonical during B1, apply deferred suffix metadata
	// (P2-R10e), clear drain/B1Ack/ReliedRange, and atomically commit at
	// BoundaryEndOff.
	finCoord, finYield := codexFinishClosedTurnDrain(
		ref, expectedFileID, drain, fenceCoord, messages, session,
		turnKey, turnSeq, ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
		chunkEndTime, drafts, currentCont, budget,
	)
	if finYield {
		fenceCoord.probeMore = true
		return fenceCoord, false, false, false
	}
	return finCoord, false, false, true
}
