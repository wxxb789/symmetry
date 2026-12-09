package providers

import (
	"context"
	"encoding/json"
	"strings"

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
	rescanRewritten := func() (collector.ScanResult, collector.SourceCursor, error) {
		rc := cursor
		rc.IncarnationSeq = cursor.IncarnationSeq + 1
		rc.CommittedOffset = 0
		rc.PrefixSHA256 = ""
		rc.TailSHA256 = ""
		rc.LastTurnSeq = 0
		rc.Continuation = nil
		rc.Session = nil
		rs, rerr := collector.ScanJSONL(ctx, ref.Path, rc)
		if rerr != nil {
			return collector.ScanResult{}, rc, rerr
		}
		rs.Rewritten = true
		rs.IncarnationSeq = rc.IncarnationSeq
		return rs, rc, nil
	}
	// P2-R10c: If a prior B2 fallback publication relied on a closing boundary
	// range [ReliedRange.StartOffset, ReliedRange.EndOffset), verify that exact
	// content range before continuing in the same incarnation. Any truncation
	// or rewrite of the relied-upon range triggers a clean rewrite
	// (IncarnationSeq += 1) from offset 0 rather than emitting duplicate
	// logical events in incarnation 1.
	budget := newCodexPollBudget()
	if !scan.Rewritten && ref.Path != "" && len(cursor.Continuation) > 0 {
		var peek codexContinuation
		decodeContinuation(cursor, &peek)
		if peek.Messages != nil && peek.Messages.ReliedRange != nil {
			rr := peek.Messages.ReliedRange
			// Avoid double-verifying the exact same range when ClosedDrain
			// will verify it immediately inside decodeCodexWithScan (P2-R10b).
			sameAsDrain := peek.Messages.ClosedDrain != nil &&
				peek.Messages.ClosedDrain.FenceOffset == rr.StartOffset &&
				peek.Messages.ClosedDrain.BoundaryEndOff == rr.EndOffset
			if !sameAsDrain {
				okRelied, _ := codexVerifyRangeChunksBounded(ref.Path, scan.FileID, rr.StartOffset, rr.ChunkEnds, rr.ChunkSHAs, budget)
				if (scan.FileID != "" && rr.FileID != "" && rr.FileID != scan.FileID) || !okRelied {
					rescan, _, rerr := rescanRewritten()
					if rerr != nil {
						return collector.ParseDelta{}, rerr
					}
					scan = rescan
				}
			}
		}
	}
	if scan.Rewritten {
		cursor.Continuation = nil
		cursor.LastTurnSeq = 0
		cursor.CommittedOffset = 0
		cursor.PrefixSHA256 = ""
		cursor.TailSHA256 = ""
		cursor.Session = nil
	}
	scanCoord := codexCheckpointCoord{
		offsetEnd: scan.NextOffset,
		prefixSHA: scan.PrefixSHA256,
		tailSHA:   scan.TailSHA256,
	}
	output, stopCoord, drainRewritten := decodeCodexWithScan(
		ctx, scan.Records, ref, cursor, scan.More, scan.FileID,
		scan.StartOffset, scanCoord, scan.RangeSHA256, budget,
	)
	if drainRewritten && !scan.Rewritten && ref.Path != "" {
		rescan, rewrittenCursor, rerr := rescanRewritten()
		if rerr != nil {
			return collector.ParseDelta{}, rerr
		}
		scan = rescan
		scanCoord = codexCheckpointCoord{
			offsetEnd: scan.NextOffset,
			prefixSHA: scan.PrefixSHA256,
			tailSHA:   scan.TailSHA256,
		}
		output, stopCoord, _ = decodeCodexWithScan(
			ctx, scan.Records, ref, rewrittenCursor, scan.More, scan.FileID,
			scan.StartOffset, scanCoord, scan.RangeSHA256, newCodexPollBudget(),
		)
	}
	delta := collector.DeltaFromScan(scan, output.Turns)
	codexApplyStopCoord(&delta, stopCoord)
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
	out, _, _ := decodeCodexWithScan(context.Background(), records, ref, cursor, false, cursor.FileID, 0, codexCheckpointCoord{}, "", newCodexPollBudget())
	return out
}

func decodeCodexWithScan(
	ctx context.Context,
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	hasMorePages bool,
	expectedFileID string,
	scanStartOffset int64,
	scanCoord codexCheckpointCoord,
	scanRangeSHA string,
	budget *codexPollBudget,
) (parseOutput, *codexCheckpointCoord, bool) {
	if budget == nil {
		budget = newCodexPollBudget()
	}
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
		model = reconstructCodexModel(ref.Path, modelOffset, expectedFileID)
	}
	// Assign a real non-empty key to the implicit initial turn (P2-R10d).
	turnKey := normalizeCodexTurnKey(saved.TurnKey)
	turnSeq := saved.TurnSeq
	lastTime := session.StartedAt
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		lastTime = cursor.Session.StartedAt
	}

	// Single unified pairing queue: every unmatched event_msg (whether from an
	// earlier page or the current page) enters messages.PendingQueue once.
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

	// Track the last consumed byte coordinate so EOF/fence checkpoints always
	// pair exact decoder state with the verified byte offset and digests.
	lastCoord := codexCheckpointCoord{
		offsetEnd: cursor.CommittedOffset,
		prefixSHA: cursor.PrefixSHA256,
		tailSHA:   cursor.TailSHA256,
	}

	flushAtCoord := func(coord codexCheckpointCoord, targetTurnKey string, flushAll bool) {
		flushed := messages.popPending(targetTurnKey, flushAll)
		flushCodexDeferred(
			flushed, coord, turnKey, messages, livePending, liveKey,
			ref, expectedFileID, lastTime, currentCont, &drafts,
		)
	}

	// If a verified closed-turn drain is already active at cursor.CommittedOffset,
	// resume it immediately before touching the regular record loop.
	startRecIdx := 0
	if drain := messages.ClosedDrain; drain != nil {
		if drain.TurnKey == turnKey &&
			drain.FenceOffset == lastCoord.offsetEnd &&
			(expectedFileID == "" || drain.FileID == "" || drain.FileID == expectedFileID) {
			stop, aborted, completed, drainRewritten := codexRunClosedTurnDrainStep(
				ctx, ref, expectedFileID, records, 0,
				tools, messages, session, &turnKey, &turnSeq,
				&ownSessionKey, &foreign, &modelOffset, &hasModelOffset, &model, &lastTime,
				&drafts, currentCont, budget, false,
			)
			if drainRewritten {
				return parseOutput{}, nil, true
			}
			if !aborted && !completed {
				return parseOutput{
					Session:      session,
					Turns:        drafts,
					Continuation: currentCont(),
					Unsupported:  tools.lostCount(),
				}, &stop, false
			}
			if completed {
				lastCoord = stop
				// If the boundary record was the very last record in the file
				// (end of this scan page and !hasMorePages), finish cleanly at EOF.
				if !hasMorePages && stop.offsetEnd >= scanCoord.offsetEnd {
					stop.probeMore = false
					return parseOutput{
						Session:      session,
						Turns:        drafts,
						Continuation: currentCont(),
						Unsupported:  tools.lostCount(),
					}, &stop, false
				}
				foundIdx := -1
				for i, rec := range records {
					if rec.Offset >= stop.offsetEnd {
						foundIdx = i
						break
					}
				}
				if foundIdx < 0 {
					return parseOutput{
						Session:      session,
						Turns:        drafts,
						Continuation: currentCont(),
						Unsupported:  tools.lostCount(),
					}, &stop, false
				}
				startRecIdx = foundIdx
			}
		} else {
			messages.clearClosedDrain()
		}
	}

	// P1-R9b: If a prior B1 drain was aborted after suffix truncation while
	// preserving B1Ack for [FenceOffset, CanonDrainOffset), and the file still
	// starts with that exact intact prefix at FenceOffset, jump directly to the
	// closed-turn boundary probe/drain so records < CanonDrainOffset (including
	// any already-ACKed canonicals) are NEVER re-emitted in incarnation 1,
	// while overflow events < CanonDrainOffset still drain cleanly in B2!
	if ack := messages.B1Ack; ack != nil &&
		ack.TurnKey == turnKey &&
		ack.FenceOffset == lastCoord.offsetEnd &&
		ack.CanonDrainOffset > lastCoord.offsetEnd &&
		(expectedFileID == "" || ack.FileID == "" || ack.FileID == expectedFileID) {
		okAckPrefix, _ := codexVerifyRangeChunksBounded(ref.Path, expectedFileID, ack.FenceOffset, ack.ChunkEnds, ack.ChunkSHAs, budget)
		if okAckPrefix {
			messages.OverflowFencedKey = turnKey
			hit, _, closed, probeMore := codexAdvanceBoundaryProbe(
				ctx, records, startRecIdx, "", false, lastCoord, turnKey, turnSeq,
				lastTime, modelOffset, hasModelOffset,
				messages, ref.Path, expectedFileID, hasMorePages,
				scanStartOffset, scanCoord, scanRangeSHA, budget,
			)
			if !closed {
				stopped := lastCoord
				stopped.probeMore = probeMore
				return parseOutput{
					Session:      session,
					Turns:        drafts,
					Continuation: currentCont(),
					Unsupported:  tools.lostCount(),
				}, &stopped, false
			}
			drainInit, okInit := codexInitClosedDrain(
				ref, expectedFileID, lastCoord, hit, turnKey,
				lastTime, modelOffset, hasModelOffset, foreign, ownSessionKey, messages, budget,
			)
			if !okInit {
				stopped := lastCoord
				stopped.probeMore = false
				return parseOutput{
					Session:      session,
					Turns:        drafts,
					Continuation: currentCont(),
					Unsupported:  tools.lostCount(),
				}, &stopped, false
			}
			messages.ClosedDrain = drainInit
			stop, aborted, completed, drainRewritten := codexRunClosedTurnDrainStep(
				ctx, ref, expectedFileID, records, startRecIdx,
				tools, messages, session, &turnKey, &turnSeq,
				&ownSessionKey, &foreign, &modelOffset, &hasModelOffset, &model, &lastTime,
				&drafts, currentCont, budget, true,
			)
			if drainRewritten {
				return parseOutput{}, nil, true
			}
			if !aborted && !completed {
				return parseOutput{
					Session:      session,
					Turns:        drafts,
					Continuation: currentCont(),
					Unsupported:  tools.lostCount(),
				}, &stop, false
			}
			if completed {
				lastCoord = stop
				if !hasMorePages && stop.offsetEnd >= scanCoord.offsetEnd {
					stop.probeMore = false
					return parseOutput{
						Session:      session,
						Turns:        drafts,
						Continuation: currentCont(),
						Unsupported:  tools.lostCount(),
					}, &stop, false
				}
				foundIdx := -1
				for i, rec := range records {
					if rec.Offset >= stop.offsetEnd {
						foundIdx = i
						break
					}
				}
				if foundIdx < 0 {
					return parseOutput{
						Session:      session,
						Turns:        drafts,
						Continuation: currentCont(),
						Unsupported:  tools.lostCount(),
					}, &stop, false
				}
				startRecIdx = foundIdx
			}
		} else {
			// The already-ACKed B1 prefix [FenceOffset, CanonDrainOffset) itself
			// was truncated or modified -> trigger rewrite (IncarnationSeq += 1).
			return parseOutput{}, nil, true
		}
	}

	// Flush any prior-turn pending fallbacks triggered by an earlier boundary
	// BEFORE reading subsequent records of the new turn.
	if len(messages.PendingQueue) > 0 {
		flushAtCoord(lastCoord, turnKey, false)
	}

	unsupported := 0
	var stopCoord *codexCheckpointCoord

recordLoop:
	for recIdx := startRecIdx; recIdx < len(records); recIdx++ {
		record := records[recIdx]
		beforeDrafts := len(drafts)
		recCoord := codexCheckpointCoord{
			offsetEnd: record.EndOffset,
			prefixSHA: record.PrefixSHA256,
			tailSHA:   record.TailSHA256,
		}
		object, ok := decodeObject(record.Line)
		if !ok {
			lastCoord = recCoord
			continue
		}
		occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
		if occurredAt.IsZero() {
			occurredAt = lastTime
		}
		// Single place to commit lastTime on record consumption, covering ALL
		// decoded records including unknown top-level record types (P2-R10f).
		consumeRecord := func() {
			if !occurredAt.IsZero() {
				lastTime = occurredAt
			}
			lastCoord = recCoord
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
			consumeRecord()
			messages.resetActiveTurnPublished(turnKey)
			flushAtCoord(recCoord, turnKey, false)
			continue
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
				consumeRecord()
				continue
			}
			entryID := fieldString(payload, "id")
			switch fieldString(payload, "type") {
			case "message":
				role := fieldString(payload, "role")
				if role != "user" && role != "assistant" {
					consumeRecord()
					continue
				}
				text := contentText(fieldRaw(payload, "content"))
				if strings.TrimSpace(text) == "" {
					consumeRecord()
					continue
				}
				pairKey := codexMirrorKey(turnKey, role, text)
				// Single canonical owner (P1-R9a):
				//   1. Check PublishedEvents first (already-published EOF fallback):
				//      consume ONE Event credit and suppress re-emission.
				//   2. Check PendingQueue next (FIFO 1-to-1): consume ONE queued
				//      event and emit this canonical with its NativeEntryID.
				//   3. Otherwise record ONE Canonical credit for a future mirror.
				if messages.consumeEventCredit(turnKey, pairKey) {
					consumeRecord()
					continue
				}
				if consumed, ok := messages.consumePending(pairKey); ok {
					delete(livePending, liveKey(consumed))
				} else {
					messages.addCanonicalCredit(pairKey)
				}
				resolved, ok := roleOf(role)
				if !ok {
					consumeRecord()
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
				consumeRecord()
				continue
			}
			switch fieldString(payload, "type") {
			case "task_started":
				consumeRecord()
				if tid := fieldString(payload, "turn_id"); tid != "" {
					turnKey = opaqueKey("turn", tid)
					messages.resetActiveTurnPublished(turnKey)
					flushAtCoord(recCoord, turnKey, false)
				}
				continue
			case "user_message", "agent_message":
			default:
				consumeRecord()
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
				consumeRecord()
				continue
			}
			pairKey := codexMirrorKey(turnKey, role, text)
			// 1. Pair one-to-one with an earlier canonical response_item.
			if messages.consumeCanonicalCredit(pairKey) {
				consumeRecord()
				continue
			}
			resolved, ok := roleOf(role)
			if !ok {
				consumeRecord()
				continue
			}
			// 2. Enforce the active-turn proof ceiling BEFORE consuming this
			//    record. Never speculatively skip an overflow event or advance
			//    the cursor past lastCoord (fenceOffset):
			//      - P2-R11a last-turn liveness: if the current page contains
			//        an immediate clean pair `event(X), [same-turn turn_context
			//        / no-ops], canonical(X)` with no boundary and no pre-fence
			//        claim on X, pair and emit canonical(X) immediately.
			//      Phase A: content-verified resumable boundary probe.
			//      Phase B: bounded two-phase closed-turn drain (B1 canonicals
			//               -> B2 chunked block-nested-loop fallbacks).
			if messages.isOverflowFenced(turnKey) || messages.activeTurnProofCount(turnKey) >= maxMessageLedger {
				messages.OverflowFencedKey = turnKey
				hit, pairHit, closed, probeMore := codexAdvanceBoundaryProbe(
					ctx, records, recIdx, pairKey, true, lastCoord, turnKey, turnSeq,
					lastTime, modelOffset, hasModelOffset,
					messages, ref.Path, expectedFileID, hasMorePages,
					scanStartOffset, scanCoord, scanRangeSHA, budget,
				)
				if pairHit != nil {
					// P2-R11a: Verified immediate pair (same-page OR cross-page)
					// `event(X), [same-turn turn_context / no-ops], canonical(X)`
					// with no distinct next turn required!
					if pairHit.hasModel {
						modelOffset = pairHit.modelOff
						hasModelOffset = true
						if ref.Path != "" {
							if m := reconstructCodexModel(ref.Path, modelOffset, expectedFileID); m != "" {
								model = m
							}
						}
					}
					if pairHit.hasTime {
						lastTime = codexDecodeTime(pairHit.lastTimeNS, true)
					}
					canonRec := pairHit.canonRec
					canonObj, _ := decodeObject(canonRec.Line)
					canonTS := timestampFromAny(fieldRaw(canonObj, "timestamp"))
					if canonTS.IsZero() {
						canonTS = lastTime
					} else {
						lastTime = canonTS
					}
					canonPayload := nested(canonObj, "payload")
					canonEntryID := fieldString(canonPayload, "id")
					canonRoleStr := fieldString(canonPayload, "role")
					canonText := contentText(fieldRaw(canonPayload, "content"))
					if canonRole, okRole := roleOf(canonRoleStr); okRole {
						beforeCanon := len(drafts)
						drafts = append(drafts, collector.TurnDraft{
							NativeEntryID:   canonEntryID,
							Role:            canonRole,
							Model:           model,
							Content:         canonText,
							NativeSeedHint:  foreign,
							OccurredAt:      canonTS,
							SourceOffsetEnd: canonRec.EndOffset,
						})
						lastCoord = codexCheckpointCoord{
							offsetEnd: canonRec.EndOffset,
							prefixSHA: canonRec.PrefixSHA256,
							tailSHA:   canonRec.TailSHA256,
						}
						stampRecordCheckpoint(drafts, beforeCanon, canonRec, currentCont())
						if session != nil && beforeCanon < len(drafts) {
							for i := beforeCanon; i < len(drafts); i++ {
								copied := *session
								drafts[i].RecordSession = &copied
							}
						}
						// If canonical(X) was on the current scan page, continue
						// from it; if it was on a later page, stop cleanly at
						// canonRec.EndOffset with More=true if bytes remain.
						canonIdx := -1
						for i := recIdx + 1; i < len(records); i++ {
							if records[i].Offset == canonRec.Offset {
								canonIdx = i
								break
							}
						}
						if canonIdx >= 0 {
							recIdx = canonIdx
							continue recordLoop
						}
						stopped := lastCoord
						stopped.probeMore = true
						stopCoord = &stopped
						break recordLoop
					}
				}
				if !closed {
					stopped := lastCoord
					stopped.probeMore = probeMore
					if !probeMore {
						unsupported++
					}
					stopCoord = &stopped
					break recordLoop
				}
				// Verified distinct turn boundary found at [hit.startOffset, hit.endOffset)!
				drainInit, okInit := codexInitClosedDrain(
					ref, expectedFileID, lastCoord, hit, turnKey,
					lastTime, modelOffset, hasModelOffset, foreign, ownSessionKey, messages, budget,
				)
				if !okInit {
					stopped := lastCoord
					stopped.probeMore = false
					unsupported++
					stopCoord = &stopped
					break recordLoop
				}
				messages.ClosedDrain = drainInit
				// Execute the first bounded step of Phase B immediately so
				// small closed turns drain smoothly and multi-page closed turns
				// keep More=true across bounded passes.
				stop, aborted, completed, drainRewritten := codexRunClosedTurnDrainStep(
					ctx, ref, expectedFileID, records, recIdx,
					tools, messages, session, &turnKey, &turnSeq,
					&ownSessionKey, &foreign, &modelOffset, &hasModelOffset, &model, &lastTime,
					&drafts, currentCont, budget, true,
				)
				if drainRewritten {
					return parseOutput{}, nil, true
				}
				if aborted {
					stop.probeMore = false
					unsupported++
					stopCoord = &stop
					break recordLoop
				}
				if completed {
					lastCoord = stop
					if !hasMorePages && stop.offsetEnd >= scanCoord.offsetEnd {
						stop.probeMore = false
						stopCoord = &stop
						break recordLoop
					}
					foundIdx := -1
					for i := recIdx; i < len(records); i++ {
						if records[i].Offset >= stop.offsetEnd {
							foundIdx = i
							break
						}
					}
					if foundIdx >= 0 {
						recIdx = foundIdx - 1
						continue recordLoop
					}
				}
				stopCoord = &stop
				break recordLoop
			}
			pf := pendingFallbackEvent{
				Key:          pairKey,
				Offset:       record.Offset,
				RecordSHA256: lineSHA256(record.Line),
				TurnKey:      turnKey,
				ModelOffset:  modelOffset,
				HasModel:     hasModelOffset,
				Foreign:      foreign,
			}
			livePending[liveKey(pf)] = collector.TurnDraft{
				Role:           resolved,
				Model:          model,
				Content:        text,
				NativeSeedHint: foreign,
				OccurredAt:     occurredAt,
			}
			if !messages.enqueuePending(pf) {
				delete(livePending, liveKey(pf))
				unsupported++
				stopped := lastCoord
				stopCoord = &stopped
				break recordLoop
			}
		}
		consumeRecord()
		stampRecordCheckpoint(drafts, beforeDrafts, record, currentCont())
		if session != nil && beforeDrafts < len(drafts) {
			for i := beforeDrafts; i < len(drafts); i++ {
				copied := *session
				drafts[i].RecordSession = &copied
			}
		}
	}

	// At EOF (no further pages pending), or right before a resting overflow
	// fence, flush any remaining deferred fallbacks at lastCoord.
	if stopCoord != nil {
		if !stopCoord.probeMore && messages.ClosedDrain == nil {
			flushAtCoord(*stopCoord, turnKey, true)
		}
	} else if !hasMorePages {
		flushAtCoord(lastCoord, turnKey, true)
	}
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: currentCont(),
		Unsupported:  unsupported + tools.lostCount(),
	}, stopCoord, false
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
// classification and exhaustive target extraction.
func parseCodexToolCall(payloadType, name string, payload jsonObject) (toolCallInfo, json.RawMessage, string) {
	rawInput, competing := codexSingleInput(payload)
	if competing {
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassOther,
			Overflow: true,
		}, nil, ""
	}
	structured := normalizeArguments(rawInput)
	contentStr := ""
	if len(structured) == 0 {
		contentStr, _ = decodeStructuredOrText(rawInput)
	}
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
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
			}, structured, contentStr
		}
		extracted := extractApplyPatchTargets(patchInput)
		if extracted.Overflow || len(extracted.Targets) == 0 {
			return toolCallInfo{
				Name:     name,
				Class:    collector.ToolClassOther,
				Overflow: true,
			}, structured, contentStr
		}
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassFile,
			Targets:  extracted.Targets,
			Overflow: false,
		}, structured, contentStr
	}
	class := codexToolClass(payloadType, name, payload, structured)
	allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
	extracted := extractToolTargets(name, structured, allowMissing)
	return toolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}, structured, contentStr
}

func codexToolClass(payloadType, name string, payload jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case hasMCPMetadata(payload), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, codexShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case payloadType == "custom_tool_call":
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
