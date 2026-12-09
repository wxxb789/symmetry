package providers

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type codexChunkEvent struct {
	pairKey       string
	role          collector.Role
	text          string
	occurredAt    time.Time
	model         string
	modelOffset   int64
	hasModel      bool
	foreign       bool
	ownSessionKey string
	ordinal       int // 1-based occurrence ordinal of pairKey in [FenceOffset, BoundaryOffset)
	offset        int64
	endOffset     int64
	prefixSHA     string
	tailSHA       string
}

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

	// Verify [FenceOffset, BoundaryEndOff) content digests within shared budget
	// (skipped ONLY when codexInitClosedDrain just verified the exact same range
	// in this poll so we never verify twice in one poll, P2-R10b).
	oversizedDrainVerify := false
	if !skipRangeVerify && ref.Path != "" && len(drain.RangeChunkEnds) > 0 {
		okRange, hitBud := codexVerifyRangeChunksBounded(
			ref.Path, expectedFileID, drain.FenceOffset,
			drain.RangeChunkEnds, drain.RangeChunkSHAs, budget,
		)
		if hitBud {
			// Budget exhausted before verifying range: yield cleanly with
			// More=true without dropping the drain (P2-R10b).
			fenceCoord.probeMore = true
			return fenceCoord, false, false, false
		}
		if !okRange {
			// If B2 already published fallbacks relying on BoundaryEndOff,
			// mutating [FenceOffset, BoundaryEndOff) invalidates relied-upon
			// proof -> trigger rewrite (IncarnationSeq += 1, P2-R10c).
			if drain.B2Published || messages.ReliedRange != nil {
				return fenceCoord, true, false, true
			}
			// Preserve ACKed B1 canonical progress + immutable PreFenceProofs
			// for [FenceOffset, CanonDrainOffset) if that prefix is still intact
			// (P1-R9b, P1-R12a). If the ACKed B1 prefix itself was mutated or
			// truncated, rotate incarnation (IncarnationSeq += 1) instead of
			// dropping the drain and replaying accepted canonicals in place
			// (P1-R13a)!
			if drain.CanonAcked && drain.CanonDrainOffset > drain.FenceOffset &&
				len(drain.CanonChunkEnds) > 0 {
				okPrefix, prefixHitBud := codexVerifyRangeChunksBounded(
					ref.Path, expectedFileID, drain.FenceOffset,
					drain.CanonChunkEnds, drain.CanonChunkSHAs, budget,
				)
				if prefixHitBud {
					// Budget exhausted before checking prefix: yield cleanly
					// with More=true so next poll checks with fresh budget (P2-R10b).
					fenceCoord.probeMore = true
					return fenceCoord, false, false, false
				}
				if !okPrefix {
					// P1-R13a: Bytes inside the already-ACKed B1 prefix
					// [FenceOffset, CanonDrainOffset) changed -> rotate incarnation!
					return fenceCoord, true, false, true
				}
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
					PreFenceProofs:   maps.Clone(drain.PreFenceProofs),
				}
			}
			messages.clearClosedDrain()
			messages.clearResolution()
			fenceCoord.probeMore = false
			return fenceCoord, true, false, false
		}
		// Explicit immutable-generation policy (P2-R10b): when a verified
		// closed turn spans >2 MiB (e.g. >65k no-ops = 5+ MiB), verification
		// alone exhausted budget.bytesLeft with 0 drain records scanned yet.
		// Allow ONE strictly bounded scan page (capped at codexDrainPollMaxBytes /
		// codexDrainPollRecordCap) via a dedicated scanBudget rather than
		// stalling at 0 records scanned forever.
		if budget.bytesLeft <= 0 && budget.recordsConsumed == 0 {
			oversizedDrainVerify = true
		}
	}
	scanBudget := budget
	if oversizedDrainVerify {
		scanBudget = newCodexPollBudget()
	}

	inMemoryWindow := len(records) > 0 &&
		records[0].Offset <= drain.FenceOffset &&
		records[len(records)-1].EndOffset >= drain.BoundaryOffset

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
				if !scanBudget.spendRecord(rec.EndOffset - rec.Offset) {
					return true, true
				}
				if !visit(rec) {
					return true, false
				}
				if scanBudget.exhausted {
					return true, true
				}
			}
			return true, false
		}
		curOff := startOff
		curPre := fromPre
		curTail := fromTail
		for curOff < endOff {
			if scanBudget.recordsLeft <= 0 || scanBudget.bytesLeft <= 0 {
				scanBudget.exhausted = true
				return true, true
			}
			res, err := collector.ProbeJSONLPageBounded(
				ctx, ref.Path, expectedFileID,
				curOff, endOff, curPre, curTail,
				scanBudget.bytesLeft, scanBudget.recordsLeft,
				func(rec collector.Record) bool {
					if !scanBudget.spendRecord(rec.EndOffset - rec.Offset) {
						return false
					}
					return visit(rec)
				},
			)
			if err != nil || res.Rewritten {
				return false, false
			}
			if scanBudget.exhausted {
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
		b1Stop, b1Aborted, b1Done := codexRunClosedTurnDrainB1(
			ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
			tools, messages, *turnKey,
			ownSessionKey, model,
			drafts,
			&b1ZeroCanonEvents, &b1EventsCapped, &b1ObservedCanon,
		)
		if b1Aborted || !b1Done {
			return b1Stop, b1Aborted, false, false
		}
		// If B1 scanned the ENTIRE turn [FenceOffset, BoundaryOffset) in this
		// single pass with ZERO canonicals and <= codexClosedDrainMaxBatch
		// events, feed those already-scanned events directly into the SAME
		// unified B2 emission path (zero extra scan cost, exact per-draft
		// SubOffset & continuation watermarks, LastConsumedTime preserved!).
		if !b1ObservedCanon && !b1EventsCapped && len(*drafts)+len(b1ZeroCanonEvents) <= codexClosedDrainMaxBatch {
			stop, b2Aborted, b2Done := codexRunClosedTurnDrainB2(
				ctx, ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
				messages, session, turnKey, turnSeq,
				ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
				drafts, currentCont, scanBudget, b1ZeroCanonEvents,
			)
			return stop, b2Aborted, b2Done, false
		}
	}
	// P2-R10b: Never replenish pollBudget mid-poll; yield with More=true once
	// drafts reach batch cap or budget is exhausted.
	if len(*drafts) >= codexClosedDrainMaxBatch || scanBudget.exhausted {
		fenceCoord.probeMore = true
		return fenceCoord, false, false, false
	}
	// ONE unified B2 drain path handles both zero-canonical and mixed turns
	// cleanly with exact per-draft SubOffset & continuation watermarks (P1-R12b).
	stop, b2Aborted, b2Done := codexRunClosedTurnDrainB2(
		ctx, ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
		messages, session, turnKey, turnSeq,
		ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
		drafts, currentCont, scanBudget, nil,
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
	model *string,
	drafts *[]collector.TurnDraft,
	b1Events *[]codexChunkEvent,
	b1EventsCapped *bool,
	b1ObservedCanon *bool,
) (stop codexCheckpointCoord, aborted bool, phaseDone bool) {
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

	// Maintain an incremental prefix SHA-256 over [FenceOffset, rec.EndOffset)
	// so EVERY stamped B1 canonical draft captures its own exact intact-prefix
	// proof in its RecordContinuation (P1-R9b)!
	prefixProof := newCodexB1PrefixProof(drain)
	updateCanonProof := func(rec collector.Record) {
		drain.CanonDrainOffset = rec.EndOffset
		drain.CanonDrainPrefix = rec.PrefixSHA256
		drain.CanonDrainTail = rec.TailSHA256
		drain.CanonAcked = true
		if ref.Path == "" {
			return
		}
		if ends, shas, okSnap := prefixProof.snapshot(); okSnap {
			drain.CanonChunkEnds = ends
			drain.CanonChunkSHAs = shas
		} else if rec.PrefixRangeSHA256 != "" && drain.FenceOffset == rec.Offset {
			drain.CanonChunkEnds = []int64{rec.EndOffset}
			drain.CanonChunkSHAs = []string{rec.PrefixRangeSHA256}
		}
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
			prefixProof.feedRecord(rec)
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
							*b1Events = append(*b1Events, codexChunkEvent{
								pairKey:       pairKey,
								role:          resolved,
								text:          text,
								occurredAt:    occurredAt,
								model:         curModel,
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
				updateCanonProof(rec)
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
						updateCanonProof(rec)
						return true
					}
					_, _ = messages.consumePending(pairKey)
					resolved, ok := roleOf(role)
					if !ok {
						return true
					}
					updateCanonProof(rec)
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
					updateCanonProof(rec)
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
					updateCanonProof(rec)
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
	if reachedCap || (hitBudget && drain.SubOffset < drain.BoundaryOffset) {
		fenceCoord.probeMore = true
		return fenceCoord, false, false
	}
	// B1 reached BoundaryOffset: transition cleanly to unified B2 starting back
	// at FenceOffset with fence-entry metadata restored while preserving
	// LastConsumedTimeNS/HasLastConsumedTS (P2-R12c).
	drain.Phase = codexDrainPhaseFallbacks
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

// codexEmitB2ChunkEvents is the SINGLE unified B2 fallback emission helper.
// It advances SubOffset and stamps exact per-draft continuation (with
// drain.Chunk cleared in the stamped snapshot) on EVERY fallback so gzip-split
// intermediate ACKs resume strictly after the last accepted fallback without
// replaying on unchanged bytes (P1-R12b).
func codexEmitB2ChunkEvents(
	ref collector.SourceRef,
	drain *codexClosedTurnDrain,
	events []codexChunkEvent,
	priorEventCnt map[string]int,
	postCanonCnt map[string]int,
	maxEmit int,
	stampDrainDraft func(collector.TurnDraft),
	messages *messageLedger,
) (emitted int, hitCap bool) {
	seen := make(map[string]int, len(events))
	savedChunk := drain.Chunk
	for _, ev := range events {
		if emitted >= maxEmit {
			return emitted, true
		}
		seen[ev.pairKey]++
		ordinal := priorEventCnt[ev.pairKey] + seen[ev.pairKey]
		preCanon := 0
		if cnt, exists := messages.Values[ev.pairKey]; exists && cnt.Canonical > 0 {
			preCanon = cnt.Canonical
		}
		preProof := drain.PreFenceProofs[ev.pairKey]
		postCanon := postCanonCnt[ev.pairKey]
		availCanon := preCanon
		if postCanon > preProof {
			availCanon += postCanon - preProof
		}
		drain.SubOffset = ev.endOffset
		drain.SubPrefixSHA = ev.prefixSHA
		drain.SubTailSHA = ev.tailSHA
		drain.LastTimeUnixNano, drain.HasLastTime = codexEncodeTime(ev.occurredAt)
		// P2-R13b: Stamp exact model and session ownership at this fallback's
		// coordinate so resuming from this draft's ACK preserves model +
		// NativeSeedHint on all subsequent fallbacks!
		drain.ModelOffset = ev.modelOffset
		drain.HasModelOffset = ev.hasModel
		drain.Foreign = ev.foreign
		drain.OwnSessionKey = ev.ownSessionKey
		if ordinal <= availCanon {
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
		emitted++
		drain.Chunk = nil
		stampDrainDraft(collector.TurnDraft{
			Role:           ev.role,
			Model:          ev.model,
			Content:        ev.text,
			NativeSeedHint: ev.foreign,
			OccurredAt:     ev.occurredAt,
		})
		drain.Chunk = savedChunk
	}
	return emitted, false
}

func codexRunClosedTurnDrainB2(
	ctx context.Context,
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
	prefetchedZeroCanon []codexChunkEvent,
) (codexCheckpointCoord, bool, bool) {
	if prefetchedZeroCanon != nil {
		codexEmitB2ChunkEvents(
			ref, drain, prefetchedZeroCanon, nil, nil,
			codexClosedDrainMaxBatch, stampDrainDraft, messages,
		)
		endTime := codexDecodeTime(drain.LastConsumedTimeNS, drain.HasLastConsumedTS)
		return codexFinishClosedTurnDrain(
			ref, expectedFileID, drain, fenceCoord, messages, session,
			turnKey, turnSeq, ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
			endTime, drafts, currentCont,
		), false, true
	}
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
								pairKey:       pairKey,
								role:          resolved,
								text:          text,
								occurredAt:    occurredAt,
								model:         curModel,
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
			// Optimization without losing any invariant: if B1 observed zero
			// canonicals (!drain.CanonAcked) AND ChunkStartOff == FenceOffset,
			// both PriorEventCnt and PostCanonCnt are guaranteed empty!
			initScanOff := drain.FenceOffset
			initScanPre := drain.FencePrefixSHA
			initScanTail := drain.FenceTailSHA
			if !drain.CanonAcked && chunkStartOff == drain.FenceOffset {
				initScanOff = drain.BoundaryOffset
				initScanPre = drain.BoundaryPrefix
				initScanTail = drain.BoundaryTail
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
				ChunkBaseOff:   chunkStartOff,
				ChunkBasePre:   chunkBasePre,
				ChunkBaseTail:  chunkBaseTail,
				ChunkBaseTS:    chunkBaseTS,
				ChunkBaseHasTS: chunkBaseHasTS,
				ChunkBaseMod:   chunkBaseMod,
				ChunkBaseHasM:  chunkBaseHasM,
				ChunkBaseFor:   chunkBaseFor,
				ChunkBaseOwn:   chunkBaseOwn,
				EventOffsets:   evOffs,
				EventKeys:      evKeys,
				ScanOffset:     initScanOff,
				ScanPrefix:     initScanPre,
				ScanTail:       initScanTail,
				PriorEventCnt:  make(map[string]int, len(chunkKeys)),
				PostCanonCnt:   make(map[string]int, len(chunkKeys)),
			}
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
				okScan, hitBudget := scanRange(
					prog.ScanPrefix, prog.ScanTail,
					prog.ScanOffset, scanEnd,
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
				if hitBudget && prog.ScanOffset < scanEnd {
					// Pause mid-chunk counting and resume on next poll!
					fenceCoord.probeMore = true
					return fenceCoord, false, false
				}
			}
			prog.ScanOffset = drain.BoundaryOffset
		}

		// Counting complete for this chunk! Reconstruct chunk drafts if resumed
		// from a prior poll where chunk was nil, strictly within shared budget!
		if len(chunk) == 0 && len(prog.EventOffsets) > 0 {
			var reconAborted, reconBudget bool
			chunk, reconAborted, reconBudget = codexReconstructB2Chunk(
				ctx, ref.Path, expectedFileID, drain, closedTurnKey, prog, budget,
			)
			if reconAborted {
				messages.clearClosedDrain()
				fenceCoord.probeMore = false
				return fenceCoord, true, false
			}
			if reconBudget {
				fenceCoord.probeMore = true
				return fenceCoord, false, false
			}
		}

		nEmitted, hitCap := codexEmitB2ChunkEvents(
			ref, drain, chunk, prog.PriorEventCnt, prog.PostCanonCnt,
			codexClosedDrainMaxBatch-emittedInB2, stampDrainDraft, messages,
		)
		emittedInB2 += nEmitted
		if hitCap {
			prog.ChunkStopped = true
			prog.ChunkEndOff = drain.SubOffset
			prog.ChunkEndPrefix = drain.SubPrefixSHA
			prog.ChunkEndTail = drain.SubTailSHA
			prog.ChunkEndTimeNS = drain.LastTimeUnixNano
			prog.HasChunkEndTS = drain.HasLastTime
			prog.ChunkModelOff = drain.ModelOffset
			prog.ChunkHasModel = drain.HasModelOffset
			prog.ChunkForeign = drain.Foreign
			prog.ChunkOwnKey = drain.OwnSessionKey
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
