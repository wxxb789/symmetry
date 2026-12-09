package providers

import (
	"context"
	"os"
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
	budget := newCodexPollBudget()
	var peek codexContinuation
	hasPeek := len(cursor.Continuation) > 0 && decodeContinuation(cursor, &peek)
	rescanRewritten := func() (collector.ScanResult, collector.SourceCursor, error) {
		rc := cursor
		rc.IncarnationSeq = cursor.IncarnationSeq + 1
		rc.CommittedOffset = 0
		rc.PrefixSHA256 = ""
		rc.TailSHA256 = ""
		rc.LastTurnSeq = 0
		rc.Continuation = nil
		rc.Session = nil
		// P2-R14c: Bound rewrite rescan strictly inside the SAME single poll
		// budget (no fresh 2 MiB bonus allowance inside the same poll!).
		maxB := budget.bytesLeft
		if maxB <= 0 {
			return collector.ScanResult{
				IncarnationSeq: rc.IncarnationSeq,
				Rewritten:      true,
				FileID:         cursor.FileID,
				More:           true,
			}, rc, nil
		}
		// P2-R15b: Route rewrite rescan through strict budgeted scanner when
		// prior I/O already ran in this poll (no uncharged large-record bypass!).
		rs, rerr := collector.ScanJSONLBoundedStrict(ctx, ref.Path, rc, maxB, codexDrainPollMaxRecords, budget.bytesConsumed > 0 || budget.recordsConsumed > 0)
		if rerr != nil {
			return collector.ScanResult{}, rc, rerr
		}
		budget.chargeScanResult(rs)
		rs.Rewritten = true
		rs.IncarnationSeq = rc.IncarnationSeq
		return rs, rc, nil
	}
	// P2-R10b / P2-R14c: Bound the initial scan inside the SAME single
	// pollBudget. On active ClosedDrain/Resolution/B1Ack resume, verify ONLY
	// the cursor window via VerifyJSONLCursor (NEVER reading uncharged record
	// lines!) and charge its exact RawBytesRead against budget.
	resumeBounded := hasPeek && peek.Messages != nil &&
		(peek.Messages.ClosedDrain != nil || peek.Messages.Resolution != nil || peek.Messages.B1Ack != nil)
	// P1-R18b / P2-R18d / P2-R18e: Hydrate any previously staged single
	// dependency (zero disk I/O so allowOversizedFirst() remains true!).
	if hasPeek && peek.StagedMeta != nil {
		codexHydrateStagedMeta(peek.StagedMeta, budget)
	}
	var scan collector.ScanResult
	var err error
	// When PendingDep is set, verify ONLY the cursor window first so we catch
	// any file rewrite/replacement before resolving PendingDep, and so we do
	// NOT waste the poll scanning an oversized record before staging its
	// dependency!
	pendingDepOnly := hasPeek && ref.Path != "" && peek.PendingDep != nil
	if (resumeBounded || pendingDepOnly) && ref.Path != "" && cursor.CommittedOffset > 0 {
		scan, err = collector.VerifyJSONLCursorBudgeted(ctx, ref.Path, cursor, budget.bytesLeft)
		if err != nil {
			return collector.ParseDelta{}, err
		}
		budget.chargeCursorBytes(scan.RawBytesRead)
		if scan.Rewritten {
			rescan, _, rerr := rescanRewritten()
			if rerr != nil {
				return collector.ParseDelta{}, rerr
			}
			scan = rescan
		} else if pendingDepOnly {
			staged := codexResolvePendingDep(ref.Path, scan.FileID, peek.PendingDep, peek.Tools, budget)
			nextPeek := peek
			nextPeek.PendingDep = nil
			nextPeek.StagedMeta = staged
			// If resolving PendingDep still left budget for the continuation
			// (not exhausted) AND this is a Resolution candidate emission (small
			// candidate), we could either return or continue; returning keeps
			// allowOversizedFirst() == true on the next poll!
			return collector.ParseDelta{
				NextOffset:     cursor.CommittedOffset,
				IncarnationSeq: scan.IncarnationSeq,
				PrefixSHA256:   cursor.PrefixSHA256,
				TailSHA256:     cursor.TailSHA256,
				FileID:         scan.FileID,
				More:           true,
				Session:        cursor.Session,
				Continuation:   encodeContinuation(nextPeek),
			}, nil
		}
	} else {
		// P2-R17f / P2-R18f: Enforce the exact same shared 2 MiB pre-I/O poll
		// budget on initial offset-0 scans and later pages alike using the ONE
		// unified freshness predicate (!budget.allowOversizedFirst()).
		scan, err = collector.ScanJSONLBoundedStrict(ctx, ref.Path, cursor, budget.bytesLeft, codexDrainPollMaxRecords, !budget.allowOversizedFirst())
		if err != nil {
			return collector.ParseDelta{}, err
		}
		budget.chargeScanResult(scan)
	}
	// P2-R10c: Verify ReliedRange before continuing in the same incarnation.
	if !scan.Rewritten && ref.Path != "" && hasPeek {
		if peek.Messages != nil && peek.Messages.ReliedRange != nil {
			rr := peek.Messages.ReliedRange
			// Avoid double-verifying the exact same range when ClosedDrain
			// will verify it immediately inside decodeCodexWithScan (P2-R10b).
			sameAsDrain := peek.Messages.ClosedDrain != nil &&
				peek.Messages.ClosedDrain.FenceOffset == rr.StartOffset &&
				peek.Messages.ClosedDrain.BoundaryEndOff == rr.EndOffset
			if !sameAsDrain {
				okRelied, hitBud := codexVerifyRangeChunksBoundedMode(ref.Path, scan.FileID, rr.StartOffset, rr.ChunkEnds, rr.ChunkSHAs, budget, true)
				if hitBud {
					return collector.ParseDelta{
						NextOffset: cursor.CommittedOffset, IncarnationSeq: scan.IncarnationSeq,
						PrefixSHA256: cursor.PrefixSHA256, TailSHA256: cursor.TailSHA256,
						FileID: scan.FileID, More: true, Session: cursor.Session, Continuation: cursor.Continuation,
					}, nil
				}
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
		// P2-R14c: Stay on the SAME single poll budget — never open a second
		// fresh budget after a rewrite inside the same poll!
		if len(scan.Records) > 0 {
			output, stopCoord, _ = decodeCodexWithScan(
				ctx, scan.Records, ref, rewrittenCursor, scan.More, scan.FileID,
				scan.StartOffset, scanCoord, scan.RangeSHA256, budget,
			)
		} else {
			output, stopCoord = parseOutput{}, nil
			scan.NextOffset = 0
			scan.PrefixSHA256 = ""
			scan.TailSHA256 = ""
		}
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
	if cursor.Session != nil {
		copied := *cursor.Session
		session = &copied
	}
	saved := codexContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	for k, info := range budget.prefetchedTools {
		if _, ok := tools.Pending[k]; ok {
			tools.live[k] = info
		}
	}
	messages := newMessageLedger(saved.Messages)
	drafts := make([]collector.TurnDraft, 0, len(records))
	ownSessionKey := saved.OwnSessionKey
	foreign := saved.Foreign
	modelOffset := saved.ModelOffset
	hasModelOffset := saved.HasModelOffset
	// P2-R16c: Reconstruct saved model lazily ONLY when an emitted draft
	// actually needs it so an oversized (>2 MiB) prior turn_context never
	// consumes the entire poll ahead of active probe/drain progress!
	modelLoaded := !hasModelOffset
	model := ""
	getModel := func() (string, bool) {
		if !modelLoaded && hasModelOffset {
			m, hitBud := reconstructCodexModelMode(ref.Path, modelOffset, expectedFileID, budget, true)
			if hitBud {
				return "", true
			}
			model = m
			modelLoaded = true
		}
		return model, false
	}
	// Assign a real non-empty key to the implicit initial turn (P2-R10d).
	turnKey := normalizeCodexTurnKey(saved.TurnKey)
	turnSeq := saved.TurnSeq
	lastTime := session.StartedAt
	if saved.HasLastConsumedTime {
		lastTime = codexDecodeTime(saved.LastConsumedTimeNS, true)
	}

	// Single unified pairing queue: every unmatched event_msg (whether from an
	// earlier page or the current page) enters messages.PendingQueue once.
	livePending := make(map[string]collector.TurnDraft)
	liveKey := func(pf pendingFallbackEvent) string {
		return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256
	}

	currentCont := func() codexContinuation {
		lctNS, hasLCT := codexEncodeTime(lastTime)
		return codexContinuation{
			Tools:               tools,
			OwnSessionKey:       ownSessionKey,
			Foreign:             foreign,
			ModelOffset:         modelOffset,
			HasModelOffset:      hasModelOffset,
			TurnKey:             turnKey,
			TurnSeq:             turnSeq,
			LastConsumedTimeNS:  lctNS,
			HasLastConsumedTime: hasLCT,
			Messages:            messages,
			PendingDep:          budget.yieldedDep,
		}
	}

	// Track the last consumed byte coordinate so EOF/fence checkpoints always
	// pair exact decoder state with the verified byte offset and digests.
	lastCoord := codexCheckpointCoord{
		offsetEnd: cursor.CommittedOffset,
		prefixSHA: cursor.PrefixSHA256,
		tailSHA:   cursor.TailSHA256,
	}

	flushAtCoord := func(coord codexCheckpointCoord, targetTurnKey string, flushAll bool) bool {
		flushed := messages.popPending(targetTurnKey, flushAll)
		return flushCodexDeferred(
			flushed, coord, turnKey, messages, livePending, liveKey,
			ref, expectedFileID, lastTime, session, currentCont, &drafts, budget,
		)
	}

	finishDrainReturn := func(stop codexCheckpointCoord) (int, *codexCheckpointCoord) {
		lastCoord = stop
		if !hasMorePages && stop.offsetEnd >= scanCoord.offsetEnd {
			stop.probeMore = false
			return -1, &stop
		}
		for i, rec := range records {
			if rec.Offset >= stop.offsetEnd {
				return i, nil
			}
		}
		if len(records) == 0 && ref.Path != "" {
			if info, statErr := os.Stat(ref.Path); statErr == nil && stop.offsetEnd >= info.Size() {
				stop.probeMore = false
			}
		}
		return -1, &stop
	}
	emitOut := func(stop *codexCheckpointCoord) (parseOutput, *codexCheckpointCoord, bool) {
		return parseOutput{Session: session, Turns: drafts, Continuation: currentCont(), Unsupported: tools.lostCount()}, stop, false
	}

	// If a verified closed-turn drain is already active at cursor.CommittedOffset,
	// resume it immediately before touching the regular record loop.
	startRecIdx := 0
	if drain := messages.ClosedDrain; drain != nil {
		if drain.TurnKey == turnKey &&
			drain.FenceOffset == lastCoord.offsetEnd &&
			(expectedFileID == "" || drain.FileID == "" || drain.FileID == expectedFileID) {
			stop, aborted, completed, drainRewritten := codexRunClosedTurnDrainStep(
				ctx, ref, expectedFileID, records, 0, scanStartOffset,
				tools, messages, session, &turnKey, &turnSeq,
				&ownSessionKey, &foreign, &modelOffset, &hasModelOffset, &model, &lastTime,
				&drafts, currentCont, budget, false,
			)
			if drainRewritten {
				return parseOutput{}, nil, true
			}
			if !aborted && !completed {
				return emitOut(&stop)
			}
			if completed {
				modelLoaded = !hasModelOffset
				if idx, retStop := finishDrainReturn(stop); retStop != nil {
					return emitOut(retStop)
				} else {
					startRecIdx = idx
				}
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
		messages.OverflowFencedKey = turnKey
		switch codexVerifyB1AckResolution(ctx, ref.Path, expectedFileID, turnKey, turnSeq, ack, messages, budget) {
		case codexDrainVerifyYield:
			stopped := lastCoord
			stopped.probeMore = true
			return emitOut(&stopped)
		case codexDrainVerifyRewrite:
			return parseOutput{}, nil, true
		}
		hit, _, closed, probeMore := codexAdvanceBoundaryProbe(
			ctx, records, startRecIdx, "", false, lastCoord, turnKey, turnSeq,
			lastTime, modelOffset, hasModelOffset,
			messages, ref.Path, expectedFileID, hasMorePages,
			scanStartOffset, scanCoord, scanRangeSHA, budget,
		)
		if !closed {
			stopped := lastCoord
			stopped.probeMore = probeMore
			return emitOut(&stopped)
		}
		drainInit, okInit, initHitBud := codexInitClosedDrain(
			ref, expectedFileID, lastCoord, hit, turnKey,
			lastTime, modelOffset, hasModelOffset, foreign, ownSessionKey, messages, budget, true,
		)
		if initHitBud {
			stopped := lastCoord
			stopped.probeMore = true
			return emitOut(&stopped)
		}
		if !okInit {
			stopped := lastCoord
			stopped.probeMore = false
			return emitOut(&stopped)
		}
		messages.ClosedDrain = drainInit
		stop, aborted, completed, drainRewritten := codexRunClosedTurnDrainStep(
			ctx, ref, expectedFileID, records, startRecIdx, scanStartOffset,
			tools, messages, session, &turnKey, &turnSeq,
			&ownSessionKey, &foreign, &modelOffset, &hasModelOffset, &model, &lastTime,
			&drafts, currentCont, budget, true,
		)
		if drainRewritten {
			return parseOutput{}, nil, true
		}
		if !aborted && !completed {
			return emitOut(&stop)
		}
		if completed {
			modelLoaded = !hasModelOffset
			if idx, retStop := finishDrainReturn(stop); retStop != nil {
				return emitOut(retStop)
			} else {
				startRecIdx = idx
			}
		}
	}

	// P2-R10b: When resuming an active Resolution probe with no scan records
	// preloaded, advance the probe directly under the shared pollBudget.
	if len(records) == 0 && messages.Resolution != nil &&
		messages.Resolution.TurnKey == turnKey &&
		messages.Resolution.FenceOffset == lastCoord.offsetEnd {
		savedRes := messages.Resolution
		hit, pairHit, closed, probeMore := codexAdvanceBoundaryProbe(
			ctx, nil, 0, messages.Resolution.PairEventKey, messages.Resolution.PairEligible,
			lastCoord, turnKey, turnSeq, lastTime, modelOffset, hasModelOffset,
			messages, ref.Path, expectedFileID, hasMorePages,
			scanStartOffset, scanCoord, scanRangeSHA, budget,
		)
		if pairHit != nil {
			emittedPair, pairBud := codexEmitImmediatePair(
				pairHit, getModel, &modelOffset, &hasModelOffset, &model, &modelLoaded,
				&lastTime, foreign, session, &drafts, &lastCoord, currentCont,
			)
			if pairBud {
				// P1-R18a / P2-R18e: Preserve the verified Resolution candidate
				// while PendingDep resolves the model so the next poll does not
				// discard the candidate and restart probing from FenceOffset!
				messages.Resolution = savedRes
				stopped := lastCoord
				stopped.probeMore = true
				return emitOut(&stopped)
			}
			if emittedPair {
				if ref.Path != "" {
					if info, statErr := os.Stat(ref.Path); statErr == nil && lastCoord.offsetEnd >= info.Size() {
						lastCoord.probeMore = false
					} else {
						lastCoord.probeMore = true
					}
				} else {
					lastCoord.probeMore = true
				}
				return emitOut(&lastCoord)
			}
		}
		if !closed {
			stopped := lastCoord
			stopped.probeMore = probeMore
			return emitOut(&stopped)
		}
		drainInit, okInit, initHitBud := codexInitClosedDrain(
			ref, expectedFileID, lastCoord, hit, turnKey,
			lastTime, modelOffset, hasModelOffset, foreign, ownSessionKey, messages, budget, true,
		)
		if initHitBud {
			stopped := lastCoord
			stopped.probeMore = true
			return emitOut(&stopped)
		}
		if !okInit {
			stopped := lastCoord
			stopped.probeMore = false
			return emitOut(&stopped)
		}
		messages.ClosedDrain = drainInit
		if savedRes != nil && savedRes.PendingBoundary != nil {
			// Prefix [FenceOffset, ScanOffset) was JUST verified incrementally
			// across polls to commit PendingBoundary; mark all prefix chunks as
			// already verified in VerifiedRangeChunks so ClosedDrain does NOT
			// re-verify the entire multi-MiB prefix a second time before B1!
			drainInit.VerifiedRangeChunks = len(savedRes.ChunkEnds)
		}
		stop, aborted, completed, drainRewritten := codexRunClosedTurnDrainStep(
			ctx, ref, expectedFileID, nil, 0, scanStartOffset,
			tools, messages, session, &turnKey, &turnSeq,
			&ownSessionKey, &foreign, &modelOffset, &hasModelOffset, &model, &lastTime,
			&drafts, currentCont, budget, true,
		)
		if drainRewritten {
			return parseOutput{}, nil, true
		}
		if !aborted && !completed {
			return emitOut(&stop)
		}
		if completed {
			if _, retStop := finishDrainReturn(stop); retStop != nil {
				return emitOut(retStop)
			}
		}
	}

	// Flush any prior-turn pending fallbacks triggered by an earlier boundary
	// BEFORE reading subsequent records of the new turn.
	if len(messages.PendingQueue) > 0 {
		if flushAtCoord(lastCoord, turnKey, false) {
			stopped := lastCoord
			stopped.probeMore = true
			return emitOut(&stopped)
		}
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
				modelLoaded = true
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
			if flushAtCoord(recCoord, turnKey, false) {
				stopped := lastCoord
				stopped.probeMore = true
				stopCoord = &stopped
				break recordLoop
			}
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
				resolved, ok := roleOf(role)
				if !ok {
					if consumed, okP := messages.consumePending(pairKey); okP {
						delete(livePending, liveKey(consumed))
					} else {
						messages.addCanonicalCredit(pairKey)
					}
					consumeRecord()
					continue
				}
				msgModel, modBud := getModel()
				if modBud {
					stopped := lastCoord
					stopped.probeMore = true
					stopCoord = &stopped
					break recordLoop
				}
				if consumed, okP := messages.consumePending(pairKey); okP {
					delete(livePending, liveKey(consumed))
				} else {
					messages.addCanonicalCredit(pairKey)
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:   entryID,
					Role:            resolved,
					Model:           msgModel,
					Content:         text,
					NativeSeedHint:  foreign,
					OccurredAt:      occurredAt,
					SourceOffsetEnd: record.EndOffset,
				})
			case "function_call", "custom_tool_call", "local_shell_call":
				tcModel, modBud := getModel()
				if modBud {
					stopped := lastCoord
					stopped.probeMore = true
					stopCoord = &stopped
					break recordLoop
				}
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
					Model:             tcModel,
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
				info, resolved, resBud := tools.resolveBudgeted(callID, true, ref.Path, expectedFileID, reconstructCodexCall, budget)
				if resBud {
					stopped := lastCoord
					stopped.probeMore = true
					stopCoord = &stopped
					break recordLoop
				}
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
					if flushAtCoord(recCoord, turnKey, false) {
						stopped := lastCoord
						stopped.probeMore = true
						stopCoord = &stopped
						break recordLoop
					}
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
					emittedPair, pairBud := codexEmitImmediatePair(
						pairHit, getModel, &modelOffset, &hasModelOffset, &model, &modelLoaded,
						&lastTime, foreign, session, &drafts, &lastCoord, currentCont,
					)
					if pairBud {
						stopped := lastCoord
						stopped.probeMore = true
						stopCoord = &stopped
						break recordLoop
					}
					if emittedPair {
						canonIdx := -1
						for i := recIdx + 1; i < len(records); i++ {
							if records[i].Offset == pairHit.canonRec.Offset {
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
				drainInit, okInit, initHitBud := codexInitClosedDrain(
					ref, expectedFileID, lastCoord, hit, turnKey,
					lastTime, modelOffset, hasModelOffset, foreign, ownSessionKey, messages, budget, true,
				)
				if initHitBud {
					stopped := lastCoord
					stopped.probeMore = true
					stopCoord = &stopped
					break recordLoop
				}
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
					ctx, ref, expectedFileID, records, recIdx, scanStartOffset,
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
					modelLoaded = !hasModelOffset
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
			evModel, modBud := getModel()
			if modBud {
				stopped := lastCoord
				stopped.probeMore = true
				stopCoord = &stopped
				break recordLoop
			}
			livePending[liveKey(pf)] = collector.TurnDraft{
				Role:           resolved,
				Model:          evModel,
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
			if flushAtCoord(*stopCoord, turnKey, true) {
				stopCoord.probeMore = true
			}
		}
	} else if !hasMorePages {
		if flushAtCoord(lastCoord, turnKey, true) {
			stopped := lastCoord
			stopped.probeMore = true
			stopCoord = &stopped
		}
	}
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: currentCont(),
		Unsupported:  unsupported + tools.lostCount(),
	}, stopCoord, false
}
