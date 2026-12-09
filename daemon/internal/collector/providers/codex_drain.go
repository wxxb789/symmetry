package providers

import (
	"context"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexClosedDrainMaxKeysObserved records the peak canonical-count map size
// observed during B2 closed-turn draining so regression tests (P2-R10b) can
// directly assert the strict <= 256 key memory bound.
var codexClosedDrainMaxKeysObserved int

type codexChunkEvent struct {
	pairKey    string
	role       collector.Role
	text       string
	occurredAt time.Time
	model      string
	foreign    bool
	ordinal    int // 1-based occurrence ordinal of pairKey in [FenceOffset, BoundaryOffset)
	endOffset  int64
	prefixSHA  string
	tailSHA    string
}

// codexRunClosedTurnDrainStep executes ONE bounded step of the two-phase
// closed-turn drain within [drain.FenceOffset, drain.BoundaryOffset):
//
//   - Authenticates [FenceOffset, BoundaryEndOff) against RangeSHA256 when
//     backed by a file on disk. Any truncation or rewrite before BoundaryEndOff
//     aborts the drain cleanly without advancing past FenceOffset.
//   - Main cursor offset NEVER advances past FenceOffset until B2 completes
//     BoundaryOffset; every emitted draft is stamped with DeferredCheckpoint=true
//     at FenceCoord and its exact post-turn RecordContinuation (P1-R9b, P2-R10c).
//   - Phase B1 drains response_item canonicals (and tool/compaction items) in
//     bounded pages (<= codexClosedDrainMaxBatch turns per pass, O(1) memory).
//     Each canonical checks PublishedEvents first, then PendingQueue (FIFO
//     1-to-1) — one canonical owner, zero speculative skips (P1-R9a).
//   - Phase B2 scans event_msg fallbacks in bounded chunks (<= 100 events,
//     <= 256 distinct keys). For each chunk, it scans [FenceOffset, BoundaryOffset)
//     counting matching canonicals ONLY for keys in the current chunk (O(256)
//     map, P2-R10b) and emits only events whose occurrence ordinal exceeds the
//     available canonical count (pre-fence canonical credits + post-fence
//     canonicals not consumed by pre-fence proofs).
//   - When B2 finishes BoundaryOffset, any unconsumed pre-fence PendingQueue
//     entries flush, the closed turn's PublishedEvents/PendingQueue reset, the
//     drain clears, and the cursor advances to BoundaryOffset (More=true).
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
) (stopCoord codexCheckpointCoord, aborted bool, completed bool) {
	drain := messages.ClosedDrain
	fenceCoord := codexCheckpointCoord{
		offsetEnd: drain.FenceOffset,
		prefixSHA: drain.FencePrefixSHA,
		tailSHA:   drain.FenceTailSHA,
	}

	if ref.Path != "" && drain.RangeSHA256 != "" {
		digest, _, ok, err := collector.HashFileRange(ref.Path, expectedFileID, drain.FenceOffset, drain.BoundaryEndOff)
		if err != nil || !ok || digest != drain.RangeSHA256 {
			messages.clearClosedDrain()
			messages.clearResolution()
			fenceCoord.probeMore = false
			return fenceCoord, true, false
		}
	}
	inMemoryWindow := len(records) > 0 &&
		records[0].Offset <= drain.FenceOffset &&
		records[len(records)-1].EndOffset >= drain.BoundaryOffset

	scanRange := func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record) bool) bool {
		if ref.Path == "" || inMemoryWindow {
			for i := startIdx; i < len(records); i++ {
				rec := records[i]
				if rec.Offset < startOff {
					continue
				}
				if endOff > 0 && rec.Offset >= endOff {
					break
				}
				if !visit(rec) {
					return true
				}
			}
			return true
		}
		curOff := startOff
		curPre := fromPre
		curTail := fromTail
		for curOff < endOff {
			res, err := collector.ProbeJSONLPage(
				ctx, ref.Path, expectedFileID,
				curOff, endOff, curPre, curTail, 0,
				visit,
			)
			if err != nil || res.Rewritten {
				return false
			}
			if res.Stopped || res.NextOffset <= curOff {
				return true
			}
			curOff = res.NextOffset
			curPre = res.PrefixSHA256
			curTail = res.TailSHA256
			if !res.More {
				break
			}
		}
		return true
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
			tools, messages, session, *turnKey,
			ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime,
		)
		if b1Aborted || !b1Done {
			return b1Stop, b1Aborted, false
		}
		// B1 finished BoundaryOffset with room left in this pass: continue
		// straight into B2 if we still have budget, otherwise let the next
		// pass run B2.
		if len(*drafts) >= codexClosedDrainMaxBatch {
			return b1Stop, false, false
		}
	}
	return codexRunClosedTurnDrainB2(
		ref, expectedFileID, drain, fenceCoord, scanRange, stampDrainDraft,
		messages, turnKey, turnSeq, ownSessionKey, foreign, modelOffset, hasModelOffset, model, lastTime, drafts, currentCont,
	)
}

func codexRunClosedTurnDrainB1(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	scanRange func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record) bool) bool,
	stampDrainDraft func(collector.TurnDraft),
	tools *toolLedger,
	messages *messageLedger,
	session *collector.CollectedSession,
	turnKey string,
	ownSessionKey *string,
	foreign *bool,
	modelOffset *int64,
	hasModelOffset *bool,
	model *string,
	lastTime *time.Time,
) (stop codexCheckpointCoord, aborted bool, phaseDone bool) {
	curTime := *lastTime
	if drain.LastTimeUnixNano != 0 {
		curTime = time.Unix(0, drain.LastTimeUnixNano).UTC()
	}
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
	ok := scanRange(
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
			drain.LastTimeUnixNano = curTime.UnixNano()

			switch fieldString(object, "type") {
			case "session_meta":
				payload := nested(object, "payload")
				if id := fieldString(payload, "id"); id != "" {
					key := opaqueKey("session", id)
					if curOwnKey == "" {
						curOwnKey = key
						*ownSessionKey = key
					}
					curForeign = curOwnKey != key
					*foreign = curForeign
					drain.OwnSessionKey = curOwnKey
					drain.Foreign = curForeign
				}
				if git := nested(payload, "git"); git != nil {
					if branch := fieldString(git, "branch"); branch != "" {
						session.GitBranch = branch
					}
				}
			case "turn_context":
				payload := nested(object, "payload")
				if value := fieldString(payload, "model"); value != "" {
					curModel = value
					curModelOff = rec.Offset
					curHasModel = true
					*model = value
					*modelOffset = curModelOff
					*hasModelOffset = true
					drain.ModelOffset = curModelOff
					drain.HasModelOffset = true
				}
			case "compacted", "compaction":
				payload := nested(object, "payload")
				content := fieldString(payload, "message")
				if content == "" {
					content = fieldString(payload, "summary")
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
					pairKey := codexMirrorKey(turnKey, role, text)
					// Single canonical owner: check PublishedEvents first,
					// then PendingQueue (FIFO 1-to-1).
					if messages.consumeEventCredit(turnKey, pairKey) {
						return true
					}
					_, _ = messages.consumePending(pairKey)
					resolved, ok := roleOf(role)
					if !ok {
						return true
					}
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
	if reachedCap {
		fenceCoord.probeMore = true
		return fenceCoord, false, false
	}
	// B1 reached BoundaryOffset: transition to B2 starting back at FenceOffset
	// with fence-entry metadata restored so each B2 event gets its own active
	// model/foreign/timestamp.
	drain.Phase = codexDrainPhaseFallbacks
	drain.SubOffset = drain.FenceOffset
	drain.SubPrefixSHA = drain.FencePrefixSHA
	drain.SubTailSHA = drain.FenceTailSHA
	drain.LastTimeUnixNano = drain.FenceLastTimeNano
	drain.ModelOffset = drain.FenceModelOffset
	drain.HasModelOffset = drain.FenceHasModel
	drain.Foreign = drain.FenceForeign
	drain.OwnSessionKey = drain.FenceOwnSession
	fenceCoord.probeMore = true
	return fenceCoord, false, true
}

func codexRunClosedTurnDrainB2(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	scanRange func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record) bool) bool,
	stampDrainDraft func(collector.TurnDraft),
	messages *messageLedger,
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
) (codexCheckpointCoord, bool, bool) {
	closedTurnKey := *turnKey
	curTime := *lastTime
	if drain.LastTimeUnixNano != 0 {
		curTime = time.Unix(0, drain.LastTimeUnixNano).UTC()
	}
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

	var chunkEndTime time.Time
	emittedInB2 := 0
	for {
		chunk := make([]codexChunkEvent, 0, codexClosedDrainMaxBatch)
		chunkKeys := make(map[string]struct{}, 32)
		chunkStoppedEarly := false
		chunkStartOff := drain.SubOffset
		chunkEndOff := drain.SubOffset
		chunkEndPre := drain.SubPrefixSHA
		chunkEndTail := drain.SubTailSHA
		chunkEndTime = curTime

		ok := scanRange(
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
					if len(chunk) >= codexClosedDrainMaxBatch || (!keyExists && len(chunkKeys) >= codexClosedDrainChunkCap) {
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

		if len(chunk) > 0 {
			// Strictly O(len(chunkKeys)) <= 256 map: ONLY keys in the current
			// chunk are inserted into priorEventCount / postCanonCount.
			priorEventCount := make(map[string]int, len(chunkKeys))
			postCanonCount := make(map[string]int, len(chunkKeys))
			if len(chunkKeys) > codexClosedDrainMaxKeysObserved {
				codexClosedDrainMaxKeysObserved = len(chunkKeys)
			}
			okScan := scanRange(
				drain.FencePrefixSHA, drain.FenceTailSHA,
				drain.FenceOffset, drain.BoundaryOffset,
				func(rec collector.Record) bool {
					object, ok := decodeObject(rec.Line)
					if !ok {
						return true
					}
					if rec.Offset < chunkStartOff {
						if evKey, _, _, isEv := codexEventMirrorKey(object, closedTurnKey); isEv {
							if _, wanted := chunkKeys[evKey]; wanted {
								priorEventCount[evKey]++
							}
						}
					}
					if cKey, isCanon := codexCanonicalMirrorKey(object, closedTurnKey); isCanon {
						if _, wanted := chunkKeys[cKey]; wanted {
							postCanonCount[cKey]++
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
			if len(postCanonCount) > codexClosedDrainMaxKeysObserved {
				codexClosedDrainMaxKeysObserved = len(postCanonCount)
			}

			seenInChunk := make(map[string]int, len(chunkKeys))
			for i := range chunk {
				ev := &chunk[i]
				seenInChunk[ev.pairKey]++
				ev.ordinal = priorEventCount[ev.pairKey] + seenInChunk[ev.pairKey]
			}

			for _, ev := range chunk {
				preCanon := 0
				if cnt, exists := messages.Values[ev.pairKey]; exists && cnt.Canonical > 0 {
					preCanon = cnt.Canonical
				}
				preProof := drain.PreFenceProofs[ev.pairKey]
				postCanon := postCanonCount[ev.pairKey]
				availCanon := preCanon
				if postCanon > preProof {
					availCanon += postCanon - preProof
				}
				drain.SubOffset = ev.endOffset
				drain.SubPrefixSHA = ev.prefixSHA
				drain.SubTailSHA = ev.tailSHA
				drain.LastTimeUnixNano = ev.occurredAt.UnixNano()
				if ev.ordinal <= availCanon {
					continue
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
		}

		if chunkStoppedEarly {
			drain.SubOffset = chunkEndOff
			drain.SubPrefixSHA = chunkEndPre
			drain.SubTailSHA = chunkEndTail
			drain.LastTimeUnixNano = chunkEndTime.UnixNano()
			drain.ModelOffset = curModelOff
			drain.HasModelOffset = curHasModel
			drain.Foreign = curForeign
			drain.OwnSessionKey = curOwnKey
			if emittedInB2 > 0 || len(*drafts) >= codexClosedDrainMaxBatch {
				fenceCoord.probeMore = true
				return fenceCoord, false, false
			}
			continue
		}
		break
	}

	// B2 finished BoundaryOffset! Flush any pre-fence PendingQueue entries not
	// matched by any canonical during B1, then atomically commit BOTH the
	// drained fallbacks AND the closing boundary record at BoundaryEndOff
	// (P2-R10c): if the boundary record is ever truncated or replaced later,
	// ScanJSONL opens a new incarnation rather than replaying a canonical into
	// incarnation 1!
	if len(messages.PendingQueue) > 0 {
		flushed := messages.popPending(closedTurnKey, true)
		flushCodexDeferred(
			flushed, fenceCoord, closedTurnKey, messages, nil,
			func(pf pendingFallbackEvent) string { return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256 },
			ref, expectedFileID, curTime, currentCont, drafts,
		)
	}
	commitOffset := drain.BoundaryEndOff
	commitPrefix := drain.BoundaryEndPrefix
	commitTail := drain.BoundaryEndTail
	if commitOffset <= 0 {
		commitOffset = drain.BoundaryOffset
		commitPrefix = drain.BoundaryPrefix
		commitTail = drain.BoundaryTail
	}
	boundaryCoord := codexCheckpointCoord{
		offsetEnd: commitOffset,
		prefixSHA: commitPrefix,
		tailSHA:   commitTail,
		probeMore: true,
	}
	// Advance turn state past the committed boundary record.
	if drain.BoundaryTurnKey != "" {
		*turnKey = drain.BoundaryTurnKey
		*turnSeq = drain.BoundaryTurnSeq
	}
	if drain.BoundaryHasModel {
		*modelOffset = drain.BoundaryModelOff
		*hasModelOffset = true
		if ref.Path != "" {
			if m := reconstructCodexModel(ref.Path, drain.BoundaryModelOff, expectedFileID); m != "" {
				*model = m
			}
		}
	}
	if drain.BoundaryTimeNano != 0 {
		*lastTime = time.Unix(0, drain.BoundaryTimeNano).UTC()
	} else {
		*lastTime = chunkEndTime
	}
	messages.clearClosedDrain()
	messages.clearResolution()
	messages.OverflowFencedKey = ""
	if messages.PublishedTurnKey == normalizeCodexTurnKey(closedTurnKey) {
		clear(messages.PublishedEvents)
		messages.PublishedTurnKey = ""
	}
	return boundaryCoord, false, true
}
