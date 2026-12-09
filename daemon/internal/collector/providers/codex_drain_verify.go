package providers

import (
	"context"
	"maps"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type codexDrainVerifyOutcome int

const (
	codexDrainVerifyOK codexDrainVerifyOutcome = iota
	codexDrainVerifyYield
	codexDrainVerifyAbort
	codexDrainVerifyRewrite
)

// codexHandleDrainRangeMismatch handles a verified mismatch in
// [FenceOffset, BoundaryEndOff) for an active closed-turn drain. If B2 already
// published (or ReliedRange is set), rotates incarnation immediately.
// Otherwise marks drain.RangeInvalidated = true and verifies whether an ACKed
// B1 prefix [FenceOffset, CanonDrainOffset) is still content-intact using
// incremental chunk verification across polls (P2-R14d, P2-R15c).
func codexHandleDrainRangeMismatch(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	messages *messageLedger,
	budget *codexPollBudget,
) codexDrainVerifyOutcome {
	if drain.B2Published || messages.ReliedRange != nil {
		return codexDrainVerifyRewrite
	}
	drain.RangeInvalidated = true
	drain.VerifiedRangeChunks = 0
	if drain.CanonAcked && drain.CanonDrainOffset > drain.FenceOffset {
		if len(drain.CanonChunkEnds) == 0 || len(drain.CanonChunkEnds) != len(drain.CanonChunkSHAs) ||
			drain.CanonChunkEnds[len(drain.CanonChunkEnds)-1] != drain.CanonDrainOffset {
			return codexDrainVerifyRewrite
		}
		if drain.VerifiedAckChunks < 0 || drain.VerifiedAckChunks > len(drain.CanonChunkEnds) {
			drain.VerifiedAckChunks = 0
		}
		okPrefix, prefixHitBud := codexVerifyRangeChunksIncremental(
			ctx, ref.Path, expectedFileID, drain.FenceOffset,
			drain.CanonChunkEnds, drain.CanonChunkSHAs, &drain.VerifiedAckChunks, budget,
		)
		if prefixHitBud {
			return codexDrainVerifyYield
		}
		if !okPrefix {
			return codexDrainVerifyRewrite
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
	return codexDrainVerifyAbort
}

// codexVerifyB1AckResolution unifies B1Ack prefix verification with
// messages.Resolution so an oversized ACK prefix (>2 MiB) + multi-page
// replacement suffix verifies incrementally across polls without livelocking
// (P2-R15c), while preserving the distinction between an edited ACK prefix
// (must rotate incarnation!) and an edited replacement suffix (restart
// discovery from CanonDrainOffset).
func codexVerifyB1AckResolution(
	ctx context.Context,
	path, expectedFileID, turnKey string,
	turnSeq int,
	ack *codexB1AckProgress,
	messages *messageLedger,
	budget *codexPollBudget,
) codexDrainVerifyOutcome {
	if messages.Resolution == nil && len(ack.ChunkEnds) > 0 && len(ack.ChunkEnds) == len(ack.ChunkSHAs) &&
		ack.ChunkEnds[len(ack.ChunkEnds)-1] == ack.CanonDrainOffset {
		messages.Resolution = &codexResolutionProbe{
			TurnKey:       turnKey,
			FileID:        expectedFileID,
			FenceOffset:   ack.FenceOffset,
			ScanOffset:    ack.CanonDrainOffset,
			ScanPrefixSHA: ack.CanonPrefixSHA,
			ScanTailSHA:   ack.CanonTailSHA,
			ScanTurnSeq:   turnSeq,
			ChunkEnds:     append([]int64(nil), ack.ChunkEnds...),
			ChunkSHAs:     append([]string(nil), ack.ChunkSHAs...),
		}
	}
	if rp := messages.Resolution; rp != nil &&
		rp.TurnKey == turnKey &&
		rp.FenceOffset == ack.FenceOffset &&
		len(rp.ChunkEnds) >= len(ack.ChunkEnds) {
		if rp.VerifiedChunks < 0 || rp.VerifiedChunks > len(rp.ChunkEnds) {
			rp.VerifiedChunks = 0
		}
		if rp.VerifiedChunks < len(rp.ChunkEnds) {
			ackCount := len(ack.ChunkEnds)
			okUni, uniHitBud := codexVerifyRangeChunksIncremental(
				ctx, path, expectedFileID, ack.FenceOffset,
				rp.ChunkEnds, rp.ChunkSHAs, &rp.VerifiedChunks, budget,
			)
			if uniHitBud {
				return codexDrainVerifyYield
			}
			if !okUni {
				if rp.VerifiedChunks < ackCount {
					return codexDrainVerifyRewrite
				}
				messages.Resolution = &codexResolutionProbe{
					TurnKey:        turnKey,
					FileID:         expectedFileID,
					FenceOffset:    ack.FenceOffset,
					ScanOffset:     ack.CanonDrainOffset,
					ScanPrefixSHA:  ack.CanonPrefixSHA,
					ScanTailSHA:    ack.CanonTailSHA,
					ScanTurnSeq:    turnSeq,
					ChunkEnds:      append([]int64(nil), ack.ChunkEnds...),
					ChunkSHAs:      append([]string(nil), ack.ChunkSHAs...),
					VerifiedChunks: ackCount,
				}
				return codexDrainVerifyYield
			}
		}
		return codexDrainVerifyOK
	}
	vIdx := 0
	okAckPrefix, ackHitBud := codexVerifyRangeChunksIncremental(
		ctx, path, expectedFileID, ack.FenceOffset,
		ack.ChunkEnds, ack.ChunkSHAs, &vIdx, budget,
	)
	if ackHitBud {
		return codexDrainVerifyYield
	}
	if !okAckPrefix {
		return codexDrainVerifyRewrite
	}
	if len(ack.ChunkEnds) > 0 && len(ack.ChunkEnds) == len(ack.ChunkSHAs) &&
		ack.ChunkEnds[len(ack.ChunkEnds)-1] == ack.CanonDrainOffset {
		messages.Resolution = &codexResolutionProbe{
			TurnKey:        turnKey,
			FileID:         expectedFileID,
			FenceOffset:    ack.FenceOffset,
			ScanOffset:     ack.CanonDrainOffset,
			ScanPrefixSHA:  ack.CanonPrefixSHA,
			ScanTailSHA:    ack.CanonTailSHA,
			ScanTurnSeq:    turnSeq,
			ChunkEnds:      append([]int64(nil), ack.ChunkEnds...),
			ChunkSHAs:      append([]string(nil), ack.ChunkSHAs...),
			VerifiedChunks: len(ack.ChunkEnds),
		}
	}
	return codexDrainVerifyOK
}

// codexVerifyClosedDrainRange checks RangeInvalidated (and for oversized turns
// >2 MiB whose full range cannot be verified inside a single poll, verifies
// chunks incrementally without opening a bonus 2 MiB page, P2-R15b, P2-R15c).
// For turns <=2 MiB, verification AND payload consumption happen in ONE single
// file open inside codexMakeDrainScanner via ProbeJSONLPageVerifiedRange
// (P2-R15a), so this function does NOT run a separate pre-read open!
func codexVerifyClosedDrainRange(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	messages *messageLedger,
	budget *codexPollBudget,
) codexDrainVerifyOutcome {
	if ref.Path == "" || len(drain.RangeChunkEnds) == 0 {
		return codexDrainVerifyOK
	}
	if drain.RangeInvalidated {
		return codexHandleDrainRangeMismatch(ctx, ref, expectedFileID, drain, messages, budget)
	}
	totalRange := drain.RangeChunkEnds[len(drain.RangeChunkEnds)-1] - drain.FenceOffset
	if totalRange <= codexDrainPollMaxBytes {
		// Small/medium turn: single-read ProbeJSONLPageVerifiedRange in
		// codexMakeDrainScanner will atomically verify the entire range AND
		// parse from the exact same bytes (zero TOCTOU, P2-R15a)!
		return codexDrainVerifyOK
	}
	// Oversized (>2 MiB) turn: verify chunks incrementally until all chunks
	// have been verified at least once; then each scan step uses
	// ProbeJSONLPageVerifiedSlice to re-verify AND parse the exact chunk(s)
	// being consumed in a single open (P2-R15a, P2-R15b, P2-R15d).
	if drain.VerifiedRangeChunks < len(drain.RangeChunkEnds) {
		okRange, hitBud := codexVerifyRangeChunksIncremental(
			ctx, ref.Path, expectedFileID, drain.FenceOffset,
			drain.RangeChunkEnds, drain.RangeChunkSHAs, &drain.VerifiedRangeChunks, budget,
		)
		if hitBud {
			return codexDrainVerifyYield
		}
		if !okRange {
			return codexHandleDrainRangeMismatch(ctx, ref, expectedFileID, drain, messages, budget)
		}
	}
	return codexDrainVerifyOK
}

// codexVerifyDrainClosingBoundary proves the closing boundary chunk(s)
// covering [drain.BoundaryOffset, drain.BoundaryEndOff) match their discovery
// proof RIGHT NOW before B2 publishes a fallback or commits the boundary
// checkpoint (P1-R16a). Without this check, an oversized (>2 MiB) drain whose
// closing boundary is its own proof chunk could publish or commit a stale
// boundary after VerifiedRangeChunks == len(RangeChunkEnds) from an earlier poll.
func codexVerifyDrainClosingBoundary(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	budget *codexPollBudget,
) codexDrainVerifyOutcome {
	if ref.Path == "" || drain == nil || len(drain.RangeChunkEnds) == 0 || len(drain.RangeChunkEnds) != len(drain.RangeChunkSHAs) {
		return codexDrainVerifyOK
	}
	maxB := int64(codexDrainPollMaxBytes)
	allowOversizedFirst := true
	if budget != nil {
		if budget.bytesLeft <= 0 {
			// P2-R17f: Strict shared pre-I/O poll budget — never grant a
			// post-exhaustion bonus window!
			budget.exhausted = true
			return codexDrainVerifyYield
		}
		maxB = budget.bytesLeft
		allowOversizedFirst = budget.allowOversizedFirst()
	}
	bytesRead, ok, hitBud, err := collector.VerifyFileRangeTailChunks(
		ctx, ref.Path, expectedFileID,
		drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs,
		drain.BoundaryOffset, maxB, allowOversizedFirst,
	)
	if budget != nil && bytesRead > 0 {
		budget.chargeRawBytes(bytesRead)
	}
	if err != nil {
		return codexDrainVerifyAbort
	}
	if hitBud {
		if budget != nil {
			budget.exhausted = true
		}
		return codexDrainVerifyYield
	}
	if !ok {
		return codexDrainVerifyRewrite
	}
	return codexDrainVerifyOK
}

// codexClosingBoundaryBytes returns the exact byte length of the closing
// boundary chunk(s) covering [drain.BoundaryOffset, drain.BoundaryEndOff).
func codexClosingBoundaryBytes(drain *codexClosedTurnDrain) int64 {
	if drain == nil || len(drain.RangeChunkEnds) == 0 {
		return 0
	}
	firstStart := drain.FenceOffset
	for i, cEnd := range drain.RangeChunkEnds {
		if cEnd > drain.BoundaryOffset {
			if i > 0 {
				firstStart = drain.RangeChunkEnds[i-1]
			}
			break
		}
	}
	return drain.RangeChunkEnds[len(drain.RangeChunkEnds)-1] - firstStart
}

// codexVerifyDrainClosingBoundaryCurrentProof verifies an oversized (>2 MiB)
// closing boundary chunk(s) directly against current file bytes right before
// B2 fallback publication so no stale persisted ClosingVerified flag ever
// authorizes emitting fallbacks after an in-place boundary edit (P1-R18c).
func codexVerifyDrainClosingBoundaryCurrentProof(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	budget *codexPollBudget,
) codexDrainVerifyOutcome {
	if ref.Path == "" || drain == nil || len(drain.RangeChunkEnds) == 0 || len(drain.RangeChunkEnds) != len(drain.RangeChunkSHAs) {
		return codexDrainVerifyOK
	}
	bytesRead, ok, _, err := collector.VerifyFileRangeTailChunks(
		ctx, ref.Path, expectedFileID,
		drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs,
		drain.BoundaryOffset, 0, true,
	)
	if budget != nil && bytesRead > 0 {
		budget.chargeRawBytes(bytesRead)
	}
	if err != nil {
		return codexDrainVerifyAbort
	}
	if !ok {
		return codexDrainVerifyRewrite
	}
	return codexDrainVerifyOK
}

// codexDrainScanAdvance records verified byte progress across a page, including
// whitespace-only pages that emitted zero records (P2-R15d).
type codexDrainScanAdvance struct {
	segStart  int64
	nextOff   int64
	prefixSHA string
	tailSHA   string
	rangeSHA  string
}

type codexDrainScanOutcome int

const (
	codexDrainScanOK codexDrainScanOutcome = iota
	codexDrainScanBudget
	codexDrainScanMismatch
	codexDrainScanError
)

// codexMakeDrainScanner builds the single bounded range scanner shared by B1
// and B2.
//   - P2-R15a: On file-backed reads, ALWAYS verifies against drain's discovery
//     chunk proof IN THE SAME SINGLE FILE READ that supplies the parsed bytes
//     (ProbeJSONLPageVerifiedRange for <=2 MiB turns, ProbeJSONLPageVerifiedSlice
//     for oversized >2 MiB turns), so equal-length same-mtime mutations can
//     NEVER publish mixed-generation records!
//   - P2-R15b: Strictly enforces the single unified pollBudget pre-I/O with
//     ZERO bonus 2 MiB page-allowance resets after verification!
//   - P2-R15d: Calls onAdvance with verified NextOffset, PrefixSHA256,
//     TailSHA256, and RangeSHA256 even when a page consumed only whitespace
//     lines (0 records emitted) so SubOffset and B1Progress proof advance every
//     poll!
func codexMakeDrainScanner(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	records []collector.Record,
	startIdx int,
	scanStartOffset int64,
	inMemoryWindow bool,
	budget *codexPollBudget,
) func(
	fromPre, fromTail string,
	startOff, endOff int64,
	visit func(collector.Record, int64) bool,
	onAdvance func(codexDrainScanAdvance),
) codexDrainScanOutcome {
	return func(
		fromPre, fromTail string,
		startOff, endOff int64,
		visit func(collector.Record, int64) bool,
		onAdvance func(codexDrainScanAdvance),
	) codexDrainScanOutcome {
		if ref.Path == "" || inMemoryWindow {
			segStart := scanStartOffset
			if ref.Path == "" {
				segStart = -1
			}
			for i := startIdx; i < len(records); i++ {
				rec := records[i]
				if rec.Offset < startOff {
					continue
				}
				if endOff > 0 && rec.Offset >= endOff {
					break
				}
				if !budget.spendRecordLargePermitted(rec.EndOffset - rec.Offset) {
					return codexDrainScanBudget
				}
				if !visit(rec, segStart) {
					return codexDrainScanOK
				}
				if budget.exhausted {
					return codexDrainScanBudget
				}
			}
			return codexDrainScanOK
		}
		useVerifiedRange := drain != nil && len(drain.RangeChunkEnds) > 0 && len(drain.RangeChunkEnds) == len(drain.RangeChunkSHAs)
		totalRange := int64(0)
		if useVerifiedRange {
			totalRange = drain.RangeChunkEnds[len(drain.RangeChunkEnds)-1] - drain.FenceOffset
		}
		curOff := startOff
		curPre := fromPre
		curTail := fromTail
		for curOff < endOff {
			if budget.recordsLeft <= 0 {
				budget.exhausted = true
				return codexDrainScanBudget
			}
			// P2-R15b / P2-R18f: Strict single poll budget using ONE unified
			// pre-I/O freshness rule (!budget.allowOversizedFirst()).
			strictCap := !budget.allowOversizedFirst()
			if budget.bytesLeft <= 0 {
				budget.exhausted = true
				return codexDrainScanBudget
			}
			pageMaxBytes := budget.bytesLeft
			pageMaxLines := budget.recordsLeft
			segStart := curOff
			var recCharged int64
			var hitBudInCallback bool
			var lastRecEnd int64 = curOff

			callback := func(rec collector.Record) bool {
				recLen := rec.EndOffset - rec.Offset
				if !budget.spendRecordLargePermitted(recLen) {
					hitBudInCallback = true
					return false
				}
				recCharged += recLen
				lastRecEnd = rec.EndOffset
				return visit(rec, segStart)
			}

			var nextOff int64
			var nextPre, nextTail, nextRangeSHA string
			var rawBytesRead int64
			var more, stopped, rangeMismatch, rewritten, budgetHit bool
			var readErr error

			if useVerifiedRange {
				var vRes collector.VerifiedRangePageResult
				if totalRange <= codexDrainPollMaxBytes {
					vRes, readErr = collector.ProbeJSONLPageVerifiedRange(
						ctx, ref.Path, expectedFileID,
						drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs,
						curOff, endOff, curPre, curTail,
						pageMaxBytes, pageMaxLines, strictCap, callback,
					)
				} else {
					vRes, readErr = collector.ProbeJSONLPageVerifiedSlice(
						ctx, ref.Path, expectedFileID,
						drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs,
						curOff, endOff, curPre, curTail,
						pageMaxBytes, pageMaxLines, strictCap, callback,
					)
				}
				nextOff = vRes.NextOffset
				nextPre = vRes.PrefixSHA256
				nextTail = vRes.TailSHA256
				nextRangeSHA = vRes.RangeSHA256
				rawBytesRead = vRes.RawBytesRead
				more = vRes.More
				stopped = vRes.Stopped
				rangeMismatch = vRes.RangeMismatch
				rewritten = vRes.Rewritten
				budgetHit = vRes.BudgetHit
			} else {
				pRes, pErr := collector.ProbeJSONLPageStrict(
					ctx, ref.Path, expectedFileID,
					curOff, endOff, curPre, curTail,
					pageMaxBytes, pageMaxLines, strictCap, callback,
				)
				readErr = pErr
				nextOff = pRes.NextOffset
				nextPre = pRes.PrefixSHA256
				nextTail = pRes.TailSHA256
				nextRangeSHA = pRes.RangeSHA256
				rawBytesRead = pRes.RawBytesRead
				more = pRes.More
				stopped = pRes.Stopped
				rewritten = pRes.Rewritten
				budgetHit = pRes.BudgetHit
			}

			if extra := rawBytesRead - recCharged; extra > 0 {
				budget.chargeRawBytes(extra)
			}
			if readErr != nil {
				return codexDrainScanError
			}
			if rangeMismatch || rewritten {
				return codexDrainScanMismatch
			}
			// P2-R15d: ALWAYS notify caller when scanner advanced verified
			// bytes beyond lastRecEnd (e.g., whitespace-only lines with 0
			// emitted records) BEFORE returning on budget exhaustion!
			if !hitBudInCallback && nextOff > lastRecEnd && onAdvance != nil {
				onAdvance(codexDrainScanAdvance{
					segStart:  segStart,
					nextOff:   nextOff,
					prefixSHA: nextPre,
					tailSHA:   nextTail,
					rangeSHA:  nextRangeSHA,
				})
			}
			if hitBudInCallback || budgetHit || budget.exhausted {
				budget.exhausted = true
				return codexDrainScanBudget
			}
			if stopped || nextOff <= curOff {
				return codexDrainScanOK
			}
			curOff = nextOff
			curPre = nextPre
			curTail = nextTail
			if !more {
				break
			}
		}
		return codexDrainScanOK
	}
}

// codexReconstructB2Chunk reconstructs chunk event drafts strictly within the
// shared poll budget AND bound to the drain's verified range chunks (P2-R15a,
// P2-R15b).
func codexReconstructB2Chunk(
	ctx context.Context,
	path, expectedFileID string,
	drain *codexClosedTurnDrain,
	closedTurnKey string,
	prog *codexDrainChunkProgress,
	budget *codexPollBudget,
) (out []codexChunkEvent, aborted bool, mismatch bool, hitBudget bool) {
	if path == "" {
		return nil, true, false, false
	}
	curTime := codexDecodeTime(prog.ChunkBaseTS, prog.ChunkBaseHasTS)
	curModel := ""
	curModelOff := prog.ChunkBaseMod
	curHasModel := prog.ChunkBaseHasM
	curModelLoaded := !curHasModel
	curForeign := prog.ChunkBaseFor
	curOwnKey := prog.ChunkBaseOwn
	getCurModel := func() (string, bool) {
		if !curModelLoaded && curHasModel {
			m, hitBud := reconstructCodexModelMode(path, curModelOff, expectedFileID, budget, true)
			if hitBud {
				return "", true
			}
			curModel = m
			curModelLoaded = true
		}
		return curModel, false
	}

	wantedOffs := make(map[int64]int, len(prog.EventOffsets))
	for i, off := range prog.EventOffsets {
		wantedOffs[off] = i
	}
	out = make([]codexChunkEvent, len(prog.EventOffsets))
	filled := 0

	curOff := prog.ChunkBaseOff
	curPre := prog.ChunkBasePre
	curTail := prog.ChunkBaseTail
	if curOff == 0 && prog.ChunkStartOff > 0 {
		curOff = prog.ChunkStartOff
		curPre = drain.SubPrefixSHA
		curTail = drain.SubTailSHA
	}
	useVerifiedRange := drain != nil && len(drain.RangeChunkEnds) > 0 && len(drain.RangeChunkEnds) == len(drain.RangeChunkSHAs)
	totalRange := int64(0)
	if useVerifiedRange {
		totalRange = drain.RangeChunkEnds[len(drain.RangeChunkEnds)-1] - drain.FenceOffset
	}
	for curOff < prog.ChunkEndOff {
		if budget != nil && budget.recordsLeft <= 0 {
			budget.exhausted = true
			return nil, false, false, true
		}
		// P2-R18f: Use the exact same unified freshness predicate as scanners
		// and random reads so prior verification bytes are never ignored.
		strictReconCap := budget != nil && !budget.allowOversizedFirst()
		if budget != nil && budget.bytesLeft <= 0 {
			budget.exhausted = true
			return nil, false, false, true
		}
		maxB := int64(codexDrainPollMaxBytes)
		maxR := codexDrainPollMaxRecords
		if budget != nil {
			maxB = budget.bytesLeft
			maxR = budget.recordsLeft
		}
		var recCharged int64
		var hitBudCB bool
		cb := func(rec collector.Record) bool {
			recLen := rec.EndOffset - rec.Offset
			if budget != nil && !budget.spendRecordLargePermitted(recLen) {
				hitBudCB = true
				return false
			}
			recCharged += recLen
			object, ok := decodeObject(rec.Line)
			if !ok {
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
					curModelLoaded = true
					curModelOff = rec.Offset
					curHasModel = true
				}
			}
			if idx, want := wantedOffs[rec.Offset]; want {
				pairKey, roleStr, text, isEv := codexEventMirrorKey(object, closedTurnKey)
				resolved, validRole := roleOf(roleStr)
				if isEv && validRole {
					evModel, modHitBud := getCurModel()
					if modHitBud {
						hitBudCB = true
						return false
					}
					out[idx] = codexChunkEvent{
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
					}
					filled++
				}
			}
			return true
		}

		var nextOff int64
		var nextPre, nextTail string
		var rawRead int64
		var more, rangeMismatch, rewritten, budHit bool
		var readErr error
		if useVerifiedRange {
			var vRes collector.VerifiedRangePageResult
			if totalRange <= codexDrainPollMaxBytes {
				vRes, readErr = collector.ProbeJSONLPageVerifiedRange(
					ctx, path, expectedFileID,
					drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs,
					curOff, prog.ChunkEndOff, curPre, curTail,
					maxB, maxR, strictReconCap, cb,
				)
			} else {
				vRes, readErr = collector.ProbeJSONLPageVerifiedSlice(
					ctx, path, expectedFileID,
					drain.FenceOffset, drain.RangeChunkEnds, drain.RangeChunkSHAs,
					curOff, prog.ChunkEndOff, curPre, curTail,
					maxB, maxR, strictReconCap, cb,
				)
			}
			nextOff = vRes.NextOffset
			nextPre = vRes.PrefixSHA256
			nextTail = vRes.TailSHA256
			rawRead = vRes.RawBytesRead
			more = vRes.More
			rangeMismatch = vRes.RangeMismatch
			rewritten = vRes.Rewritten
			budHit = vRes.BudgetHit
		} else {
			pRes, pErr := collector.ProbeJSONLPageStrict(
				ctx, path, expectedFileID,
				curOff, prog.ChunkEndOff, curPre, curTail,
				maxB, maxR, strictReconCap, cb,
			)
			readErr = pErr
			nextOff = pRes.NextOffset
			nextPre = pRes.PrefixSHA256
			nextTail = pRes.TailSHA256
			rawRead = pRes.RawBytesRead
			more = pRes.More
			rewritten = pRes.Rewritten
			budHit = pRes.BudgetHit
		}
		if extra := rawRead - recCharged; extra > 0 && budget != nil {
			budget.chargeRawBytes(extra)
		}
		if readErr != nil {
			return nil, true, false, false
		}
		if rangeMismatch || rewritten {
			return nil, false, true, false
		}
		if hitBudCB || (budHit && filled < len(prog.EventOffsets)) || (budget != nil && budget.exhausted && nextOff < prog.ChunkEndOff && filled < len(prog.EventOffsets)) {
			return nil, false, false, true
		}
		if nextOff <= curOff {
			return nil, true, false, false
		}
		curOff = nextOff
		curPre = nextPre
		curTail = nextTail
		if !more || filled == len(prog.EventOffsets) {
			break
		}
	}
	if filled != len(prog.EventOffsets) {
		return nil, true, false, false
	}
	return out, false, false, false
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

// codexCompleteB2Chunk advances drain state after codexEmitB2ChunkEvents and
// clears drain.Chunk (kept in codex_drain_verify.go so codex_drain.go stays
// well below the 1,000 LOC ceiling).
func codexCompleteB2Chunk(
	drain *codexClosedTurnDrain,
	prog *codexDrainChunkProgress,
	hitCap bool,
) bool {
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
	return chunkStoppedEarly
}

// codexNewB2ChunkProgress constructs a resumable codexDrainChunkProgress for a
// newly collected B2 chunk.
func codexNewB2ChunkProgress(
	drain *codexClosedTurnDrain,
	chunk []codexChunkEvent,
	chunkKeys map[string]struct{},
	chunkStartOff, chunkEndOff int64,
	chunkBasePre, chunkBaseTail string,
	chunkEndPre, chunkEndTail string,
	chunkEndTime time.Time,
	chunkStoppedEarly bool,
	curModelOff int64, curHasModel, curForeign bool, curOwnKey string,
	chunkBaseTS int64, chunkBaseHasTS bool,
	chunkBaseMod int64, chunkBaseHasM, chunkBaseFor bool, chunkBaseOwn string,
) *codexDrainChunkProgress {
	endNS, hasEndTS := codexEncodeTime(chunkEndTime)
	evOffs := make([]int64, len(chunk))
	evKeys := make([]string, len(chunk))
	for i, ev := range chunk {
		evOffs[i] = ev.offset
		evKeys[i] = ev.pairKey
	}
	initScanOff := drain.FenceOffset
	initScanPre := drain.FencePrefixSHA
	initScanTail := drain.FenceTailSHA
	if !drain.CanonAcked && chunkStartOff == drain.FenceOffset {
		initScanOff = drain.BoundaryOffset
		initScanPre = drain.BoundaryPrefix
		initScanTail = drain.BoundaryTail
	}
	return &codexDrainChunkProgress{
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
}

// codexTransitionDrainB1ToB2 resets drain cursors back to FenceOffset for B2
// fallback emission while preserving LastConsumedTimeNS/HasLastConsumedTS.
func codexTransitionDrainB1ToB2(drain *codexClosedTurnDrain) {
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
	drain.B1ProgressEnds = nil
	drain.B1ProgressSHAs = nil
	drain.Chunk = nil
}

// codexSaveB1ProgressProof snapshots prefixProof into drain.B1ProgressEnds/SHAs
// when B1 yields mid-turn.
func codexSaveB1ProgressProof(path string, drain *codexClosedTurnDrain, prefixProof *codexB1PrefixProof) {
	if path != "" && drain.SubOffset > drain.FenceOffset {
		if ends, shas, okSnap := prefixProof.snapshot(); okSnap && len(ends) > 0 && ends[len(ends)-1] == drain.SubOffset {
			drain.B1ProgressEnds = ends
			drain.B1ProgressSHAs = shas
		}
	}
}

type codexDrainSubSnapshot struct {
	subOff, timeNS, consumedNS int64
	subPre, subTail            string
	hasTime, hasConsumed       bool
}

func codexCaptureDrainSub(drain *codexClosedTurnDrain) codexDrainSubSnapshot {
	return codexDrainSubSnapshot{
		subOff: drain.SubOffset, subPre: drain.SubPrefixSHA, subTail: drain.SubTailSHA,
		timeNS: drain.LastTimeUnixNano, hasTime: drain.HasLastTime,
		consumedNS: drain.LastConsumedTimeNS, hasConsumed: drain.HasLastConsumedTS,
	}
}

func (s codexDrainSubSnapshot) restore(drain *codexClosedTurnDrain) {
	drain.SubOffset, drain.SubPrefixSHA, drain.SubTailSHA = s.subOff, s.subPre, s.subTail
	drain.LastTimeUnixNano, drain.HasLastTime = s.timeNS, s.hasTime
	drain.LastConsumedTimeNS, drain.HasLastConsumedTS = s.consumedNS, s.hasConsumed
}
