package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexApplySessionMetaAtOffset applies session_meta git.branch at metaOffset
// ONLY when its checkpoint commits (P2-R10e).
func codexApplySessionMetaAtOffset(path, expectedFileID string, metaOffset int64, session *collector.CollectedSession, budget *codexPollBudget) (hitBudget bool) {
	if path == "" || metaOffset < 0 || session == nil {
		return false
	}
	if budget != nil && budget.prefetchedMeta != nil {
		if branch, ok := budget.prefetchedMeta[metaOffset]; ok {
			if branch != "" {
				session.GitBranch = branch
			}
			return false
		}
	}
	line, err := readRecordAtBudgeted(path, metaOffset, expectedFileID, budget)
	if err != nil {
		if errors.Is(err, errReadRecordBudgetExhausted) {
			if budget != nil {
				budget.recordYieldDep(codexPendingDep{Kind: "meta", Offset: metaOffset})
			}
			return true
		}
		return false
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "session_meta" {
		return false
	}
	if git := nested(nested(object, "payload"), "git"); git != nil {
		if branch := fieldString(git, "branch"); branch != "" {
			session.GitBranch = branch
		}
	}
	return false
}

type codexImmediatePairHit struct {
	canonRec   collector.Record
	modelOff   int64
	hasModel   bool
	modelVal   string
	lastTimeNS int64
	hasTime    bool
}

type codexBoundaryHit struct {
	startOffset  int64
	endOffset    int64
	prevPrefix   string
	prevTail     string
	endPrefix    string
	endTail      string
	nextTurnKey  string
	nextTurnSeq  int
	modelOffset  int64
	hasModel     bool
	occurredAtNS int64
	hasTime      bool
	// Single-pass discovery-bound content proof for [FenceOffset, endOffset)
	// derived directly from the exact bytes read during discovery (P2-R9e).
	rangeChunkEnds []int64
	rangeChunkSHAs []string
}

func codexExtractBoundaryHit(
	rec collector.Record,
	object jsonObject,
	prevPre, prevTail, nextKey string,
	nextSeq int,
	chunkEnds []int64,
	chunkSHAs []string,
) codexBoundaryHit {
	hit := codexBoundaryHit{
		startOffset:    rec.Offset,
		endOffset:      rec.EndOffset,
		prevPrefix:     prevPre,
		prevTail:       prevTail,
		endPrefix:      rec.PrefixSHA256,
		endTail:        rec.TailSHA256,
		nextTurnKey:    nextKey,
		nextTurnSeq:    nextSeq,
		rangeChunkEnds: append([]int64(nil), chunkEnds...),
		rangeChunkSHAs: append([]string(nil), chunkSHAs...),
	}
	if ts := timestampFromAny(fieldRaw(object, "timestamp")); !ts.IsZero() {
		hit.occurredAtNS = ts.UnixNano()
		hit.hasTime = true
	}
	if fieldString(object, "type") == "turn_context" {
		if value := fieldString(nested(object, "payload"), "model"); value != "" {
			hit.modelOffset = rec.Offset
			hit.hasModel = true
		}
	}
	return hit
}

// codexHashRecordsRange computes the exact SHA-256 hex digest of raw file bytes
// covering records[startIdx..endIdx] directly from their in-memory lines (each
// newline-terminated) ONLY when the records are contiguous from fromOffset to
// records[endIdx].EndOffset. Returns ("", false) if there are gaps/whitespace
// lines between records so the caller can fall back to the single-pass file
// RangeSHA256.
func codexHashRecordsRange(records []collector.Record, fromOffset int64, startIdx, endIdx int) (string, bool) {
	if startIdx < 0 || endIdx < startIdx || endIdx >= len(records) {
		return "", false
	}
	cur := fromOffset
	h := sha256.New()
	for i := startIdx; i <= endIdx; i++ {
		rec := records[i]
		if rec.Offset != cur || rec.EndOffset-rec.Offset != int64(len(rec.Line))+1 {
			return "", false
		}
		_, _ = h.Write(rec.Line)
		_, _ = h.Write([]byte{'\n'})
		cur = rec.EndOffset
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// codexHashSinglePassRecords derives the exact content digest for
// [fenceOffset, endOffset) STRICTLY from the exact single-pass stream that
// produced records (including any intervening blank lines/whitespace via
// Record.PrefixRangeSHA256 when fenceOffset == scanStartOffset, or from
// ScanResult.RangeSHA256, or from contiguous in-memory record lines). Never
// re-reads the file to hash a different generation (P2-R9e).
func codexHashSinglePassRecords(
	records []collector.Record,
	startIdx int,
	endIdx int,
	fenceOffset int64,
	scanStartOffset int64,
	scanEndOffset int64,
	scanRangeSHA string,
) ([]int64, []string, bool) {
	if startIdx < 0 || endIdx < startIdx || endIdx >= len(records) {
		return nil, nil, false
	}
	endOff := records[endIdx].EndOffset
	if endOff <= fenceOffset {
		return nil, nil, true
	}
	// Case 1: fenceOffset == scanStartOffset -> every record carries the exact
	// single-pass stream digest PrefixRangeSHA256 over [scanStartOffset, rec.EndOffset)
	// including ALL intervening blank lines and whitespace!
	if fenceOffset == scanStartOffset && records[endIdx].PrefixRangeSHA256 != "" {
		return []int64{endOff}, []string{records[endIdx].PrefixRangeSHA256}, true
	}
	// Case 2: entire scan page matches [fenceOffset, endOff) and ScanJSONL
	// computed the exact single-pass RangeSHA256.
	if fenceOffset == scanStartOffset && endOff == scanEndOffset && scanRangeSHA != "" {
		return []int64{endOff}, []string{scanRangeSHA}, true
	}
	// Case 3: contiguous JSONL records (no blank lines between records) ->
	// hash directly from the exact in-memory bytes that supplied the boundary!
	if digest, ok := codexHashRecordsRange(records, fenceOffset, startIdx, endIdx); ok {
		return []int64{endOff}, []string{digest}, true
	}
	return nil, nil, false
}

// codexPairTracker tracks whether records scanned after the overflow event(X)
// remain eligible for immediate pairing with canonical(X) (P2-R11a).
type codexPairTracker struct {
	eligible bool
	eventKey string
	modelOff int64
	hasModel bool
	modelVal string
	timeNS   int64
	hasTime  bool
}

func (p *codexPairTracker) step(rec collector.Record, obj jsonObject, turnKey string) (matched bool) {
	if !p.eligible {
		return false
	}
	if ts := timestampFromAny(fieldRaw(obj, "timestamp")); !ts.IsZero() {
		p.timeNS = ts.UnixNano()
		p.hasTime = true
	}
	switch fieldString(obj, "type") {
	case "session_meta", "compacted", "compaction":
		p.eligible = false
	case "turn_context":
		if val := fieldString(nested(obj, "payload"), "model"); val != "" {
			p.modelOff = rec.Offset
			p.hasModel = true
			p.modelVal = val
		}
	case "event_msg":
		if _, _, _, isEv := codexEventMirrorKey(obj, turnKey); isEv {
			p.eligible = false
		}
	case "response_item":
		payload := nested(obj, "payload")
		if payload == nil {
			return false
		}
		if fieldString(payload, "type") != "message" {
			p.eligible = false
			return false
		}
		cKey, isCanon := codexCanonicalMirrorKey(obj, turnKey)
		if !isCanon {
			return false
		}
		if cKey == p.eventKey {
			return true
		}
		p.eligible = false
	}
	return false
}

// codexAdvanceBoundaryProbe implements Phase A (single-pass content-verified
// resumable boundary & immediate-pair probe):
//   - Checks the current scan page first, deriving content proof directly from
//     the exact bytes read in this scan (P2-R9e) and recognizing both a distinct
//     turn boundary AND an immediate cross-page/same-page canonical(X) pair
//     (P2-R11a).
//   - On multi-page probes, verifies ALL previously probed chunks from
//     FenceOffset through ScanOffset strictly by content digests within the
//     shared pollBudget (no VerifyIdx skip across unverified polls, P2-R9e,
//     P2-R10b) before advancing one bounded step.
//   - Attaches the exact discovery-bound [FenceOffset, hit.endOffset) chunk
//     proof directly to codexBoundaryHit so codexInitClosedDrain NEVER runs a
//     second pass to hash the file after discovery (P2-R9e).
func codexAdvanceBoundaryProbe(
	ctx context.Context,
	records []collector.Record,
	eventIdx int,
	pairEventKey string,
	allowPair bool,
	fenceCoord codexCheckpointCoord,
	turnKey string,
	turnSeq int,
	lastTime time.Time,
	modelOffset int64,
	hasModelOffset bool,
	messages *messageLedger,
	path string,
	expectedFileID string,
	hasMorePages bool,
	scanStartOffset int64,
	scanCoord codexCheckpointCoord,
	scanRangeSHA string,
	budget *codexPollBudget,
) (hit codexBoundaryHit, pairHit *codexImmediatePairHit, closed bool, probeMore bool) {
	turnKey = normalizeCodexTurnKey(turnKey)
	if budget == nil {
		budget = newCodexPollBudget()
	}

	pair := codexPairTracker{
		eligible: allowPair && pairEventKey != "" && messages.B1Ack == nil && messages.snapshotPreFenceProofs(turnKey)[pairEventKey] == 0,
		eventKey: pairEventKey,
		modelOff: modelOffset,
		hasModel: hasModelOffset,
	}
	pair.timeNS, pair.hasTime = codexEncodeTime(lastTime)
	if pair.eligible && eventIdx >= 0 && eventIdx < len(records) {
		if obj0, ok0 := decodeObject(records[eventIdx].Line); ok0 {
			if ts0 := timestampFromAny(fieldRaw(obj0, "timestamp")); !ts0.IsZero() {
				pair.timeNS = ts0.UnixNano()
				pair.hasTime = true
			}
		}
	}

	// 1. Scan remaining records of the current already-read scan page.
	simSeq := turnSeq
	prevPrefix := fenceCoord.prefixSHA
	prevTail := fenceCoord.tailSHA
	startScanIdx := eventIdx
	if eventIdx >= 0 && eventIdx < len(records) && allowPair && records[eventIdx].Offset >= fenceCoord.offsetEnd {
		// P2-R11a: eventIdx is the candidate overflow event itself (even when
		// preceded by blank lines after fenceCoord.offsetEnd); advance past
		// eventIdx before tracking immediate pairs or searching for boundaries.
		prevPrefix = records[eventIdx].PrefixSHA256
		prevTail = records[eventIdx].TailSHA256
		startScanIdx = eventIdx + 1
	}
	for i := startScanIdx; i < len(records); i++ {
		rec := records[i]
		object, ok := decodeObject(rec.Line)
		if ok {
			if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
				var ends []int64
				var shas []string
				if path != "" {
					var okProof bool
					proofStartIdx := eventIdx
					if proofStartIdx < 0 || proofStartIdx >= len(records) || records[proofStartIdx].Offset < fenceCoord.offsetEnd {
						proofStartIdx = startScanIdx
					}
					ends, shas, okProof = codexHashSinglePassRecords(
						records, proofStartIdx, i, fenceCoord.offsetEnd,
						scanStartOffset, scanCoord.offsetEnd, scanRangeSHA,
					)
					if !okProof {
						// P2-R9e: Never pair in-memory records with a second-read
						// file hash! When fenceOffset > scanStartOffset and
						// intervening blank lines prevented exact in-memory
						// hashing, yield at fenceOffset with More=true so the
						// next poll scans directly from fenceOffset with exact
						// single-pass PrefixRangeSHA256.
						messages.clearResolution()
						return codexBoundaryHit{}, nil, false, true
					}
				}
				messages.clearResolution()
				return codexExtractBoundaryHit(rec, object, prevPrefix, prevTail, nextKey, simSeq, ends, shas), nil, true, false
			}
			if pair.step(rec, object, turnKey) {
				messages.clearResolution()
				return codexBoundaryHit{}, &codexImmediatePairHit{
					canonRec:   rec,
					modelOff:   pair.modelOff,
					hasModel:   pair.hasModel,
					modelVal:   pair.modelVal,
					lastTimeNS: pair.timeNS,
					hasTime:    pair.hasTime,
				}, false, false
			}
		}
		prevPrefix = rec.PrefixSHA256
		prevTail = rec.TailSHA256
	}

	// 2. At EOF (or synthetic memory-only call), the turn is genuinely open.
	if (!hasMorePages && messages.Resolution == nil && messages.B1Ack == nil) || path == "" || scanCoord.offsetEnd <= 0 {
		messages.clearResolution()
		return codexBoundaryHit{}, nil, false, false
	}

	// 3. Multi-page probe: build or verify the single-pass content proof for
	//    [FenceOffset, startOffset) inside the unified poll budget (P2-R9e, P2-R10b).
	startOffset := scanCoord.offsetEnd
	startPrefix := scanCoord.prefixSHA
	startTail := scanCoord.tailSHA
	var chunkEnds []int64
	var chunkSHAs []string
	reusedSaved := false
	prefixSkippedThisPoll := false
	verifiedThisPoll := false
	var emitCandidate *codexResolutionProbe

	if rp := messages.Resolution; rp != nil &&
		rp.TurnKey == turnKey &&
		rp.FenceOffset == fenceCoord.offsetEnd &&
		(expectedFileID == "" || rp.FileID == "" || rp.FileID == expectedFileID) &&
		rp.ScanOffset >= scanCoord.offsetEnd &&
		len(rp.ChunkEnds) > 0 && len(rp.ChunkEnds) == len(rp.ChunkSHAs) &&
		rp.ChunkEnds[len(rp.ChunkEnds)-1] == rp.ScanOffset {
		// P2-R15c: Validate [FenceOffset, rp.ScanOffset) incrementally across
		// polls using rp.VerifiedChunks so an oversized ACK prefix (>2 MiB) +
		// multi-page replacement suffix NEVER livelocks re-verifying the ACK
		// prefix from byte 0 on every poll!
		if rp.VerifiedChunks < 0 || rp.VerifiedChunks > len(rp.ChunkEnds) {
			rp.VerifiedChunks = 0
		}
		if rp.VerifiedChunks < len(rp.ChunkEnds) {
			okVer, hitBud := codexVerifyRangeChunksIncremental(
				ctx, path, expectedFileID, fenceCoord.offsetEnd,
				rp.ChunkEnds, rp.ChunkSHAs, &rp.VerifiedChunks, budget,
			)
			if hitBud {
				return codexBoundaryHit{}, nil, false, true
			}
			if !okVer {
				messages.clearResolution()
				return codexBoundaryHit{}, nil, false, true
			}
			rp.PrefixNeedsReverify = false
			verifiedThisPoll = true
			// P1-R18a / P2-R17d: If a PendingBoundary was discovered while
			// prefix verification was skipped, completing prefix verification
			// right now proves [FenceOffset, ScanOffset) is intact -> commit
			// the boundary!
			if pb := rp.PendingBoundary; pb != nil && len(pb.RangeChunkEnds) > 0 && len(pb.RangeChunkEnds) == len(pb.RangeChunkSHAs) {
				hitBnd := codexBoundaryHit{
					startOffset:    pb.StartOffset,
					endOffset:      pb.EndOffset,
					prevPrefix:     pb.PrevPrefix,
					prevTail:       pb.PrevTail,
					endPrefix:      pb.EndPrefix,
					endTail:        pb.EndTail,
					nextTurnKey:    pb.NextTurnKey,
					nextTurnSeq:    pb.NextTurnSeq,
					modelOffset:    pb.ModelOffset,
					hasModel:       pb.HasModel,
					occurredAtNS:   pb.OccurredAtNS,
					hasTime:        pb.HasTime,
					rangeChunkEnds: append([]int64(nil), pb.RangeChunkEnds...),
					rangeChunkSHAs: append([]string(nil), pb.RangeChunkSHAs...),
				}
				messages.clearResolution()
				return hitBnd, nil, true, false
			}
			// P1-R18a: When a speculative immediate-pair candidate was
			// recorded while prefix verification was skipped, completing full
			// prefix verification right now authorizes reading and emitting
			// that candidate (on the next fresh poll if it exceeds remaining
			// budget).
			if rp.CandidateEndOff > rp.CandidateOffset && rp.PairEligible && allowPair && messages.B1Ack == nil {
				rp.CandidatePrefixVerified = true
				emitCandidate = rp
			}
		} else if rp.CandidatePrefixVerified && rp.CandidateEndOff > rp.CandidateOffset && rp.PairEligible && allowPair && messages.B1Ack == nil {
			emitCandidate = rp
		} else if rp.PrefixNeedsReverify {
			// P1-R17a: Prefix was NOT verified on this poll (skipped strictly
			// so a >2 MiB line at startOffset can advance). Never trust stale
			// PairEligible or commit an immediate pair/boundary across an
			// unverified prefix!
			prefixSkippedThisPoll = true
		}
		startOffset = rp.ScanOffset
		startPrefix = rp.ScanPrefixSHA
		startTail = rp.ScanTailSHA
		simSeq = rp.ScanTurnSeq
		chunkEnds = append([]int64(nil), rp.ChunkEnds...)
		chunkSHAs = append([]string(nil), rp.ChunkSHAs...)
		pair = codexPairTracker{
			eligible: rp.PairEligible && allowPair && messages.B1Ack == nil,
			eventKey: rp.PairEventKey,
			modelOff: rp.PairModelOff,
			hasModel: rp.PairHasModel,
			timeNS:   rp.PairTimeNS,
			hasTime:  rp.PairHasTime,
		}
		reusedSaved = true
	} else {
		// Derive [FenceOffset, scanCoord.offsetEnd) proof directly from the
		// already-read scan page (single-pass, never re-reading!).
		if len(records) > 0 && scanCoord.offsetEnd > fenceCoord.offsetEnd {
			proofStartIdx := eventIdx
			if proofStartIdx < 0 || proofStartIdx >= len(records) || records[proofStartIdx].Offset < fenceCoord.offsetEnd {
				proofStartIdx = startScanIdx
			}
			ends, shas, okProof := codexHashSinglePassRecords(
				records, proofStartIdx, len(records)-1, fenceCoord.offsetEnd,
				scanStartOffset, scanCoord.offsetEnd, scanRangeSHA,
			)
			if !okProof {
				// P2-R9e: Never fall back to a second disk read for proof;
				// yield at fenceOffset so the next poll scans from fenceOffset.
				messages.clearResolution()
				return codexBoundaryHit{}, nil, false, true
			}
			chunkEnds = ends
			chunkSHAs = shas
		}
	}

	// P1-R18a: Emit a verified oversized immediate-pair candidate whose prefix
	// [FenceOffset, ScanOffset) has just been proven against current content.
	if emitCandidate != nil {
		if emitCandidate.CandidatePrefixVerified && !verifiedThisPoll && len(chunkEnds) > 0 &&
			emitCandidate.CandidateEndOff-emitCandidate.CandidateOffset <= budget.bytesLeft &&
			chunkEnds[len(chunkEnds)-1]-fenceCoord.offsetEnd+emitCandidate.CandidateEndOff-emitCandidate.CandidateOffset <= budget.bytesLeft {
			vIdx := 0
			okVer, hitBud := codexVerifyRangeChunksIncremental(
				ctx, path, expectedFileID, fenceCoord.offsetEnd,
				chunkEnds, chunkSHAs, &vIdx, budget,
			)
			if hitBud {
				return codexBoundaryHit{}, nil, false, true
			}
			if !okVer {
				messages.clearResolution()
				return codexBoundaryHit{}, nil, false, true
			}
		}
		// If CandidateModelOff is set and NOT yet cached in budget.modelCache:
		// only read it BEFORE the candidate when the candidate itself is small
		// (<= 1 MiB) so we do NOT strip allowOversizedFirst() from a >2 MiB
		// candidate! For a >2 MiB candidate, reading the candidate first lets
		// emit hit PendingDep on the model once and stage it cleanly!
		if emitCandidate.CandidateHasModel && emitCandidate.CandidateModelOff >= 0 &&
			emitCandidate.CandidateEndOff-emitCandidate.CandidateOffset <= codexDrainPollMaxBytes/2 {
			if _, hitMod := reconstructCodexModelBudgeted(path, emitCandidate.CandidateModelOff, expectedFileID, budget); hitMod {
				return codexBoundaryHit{}, nil, false, true
			}
		}
		line, rErr := readRecordAtBudgeted(path, emitCandidate.CandidateOffset, expectedFileID, budget)
		if errors.Is(rErr, errReadRecordBudgetExhausted) {
			return codexBoundaryHit{}, nil, false, true
		}
		if rErr != nil {
			messages.clearResolution()
			return codexBoundaryHit{}, nil, false, true
		}
		if emitCandidate.CandidateChunkSHA != "" && lineSHA256(line) != emitCandidate.CandidateChunkSHA {
			messages.clearResolution()
			return codexBoundaryHit{}, nil, false, true
		}
		obj, okObj := decodeObject(line)
		cKey, isCanon := codexCanonicalMirrorKey(obj, turnKey)
		if !okObj || !isCanon || cKey != emitCandidate.PairEventKey {
			messages.clearResolution()
			return codexBoundaryHit{}, nil, false, true
		}
		canonRec := collector.Record{
			Offset:       emitCandidate.CandidateOffset,
			EndOffset:    emitCandidate.CandidateEndOff,
			PrefixSHA256: emitCandidate.CandidatePrefixSHA,
			TailSHA256:   emitCandidate.CandidateTailSHA,
			Line:         line,
		}
		hitPair := &codexImmediatePairHit{
			canonRec:   canonRec,
			modelOff:   emitCandidate.CandidateModelOff,
			hasModel:   emitCandidate.CandidateHasModel,
			lastTimeNS: emitCandidate.CandidateTimeNS,
			hasTime:    emitCandidate.CandidateHasTime,
		}
		messages.clearResolution()
		return codexBoundaryHit{}, hitPair, false, false
	}

	// When prefix verification consumed budget in this poll (e.g. verifying an
	// 8 MiB chunk) and we are NOT holding a Candidate or PendingBoundary, skip
	// probing only if bytesLeft <= 0; otherwise probe normally within budget!

	// P2-R15b / P2-R18f: Enforce shared pollBudget strictly BEFORE
	// ProbeJSONLPageStrict using the ONE unified freshness rule
	// (!budget.allowOversizedFirst()) with ZERO bonus 2 MiB page-allowance
	// resets!
	probeMaxBytes := budget.bytesLeft
	probeMaxRecords := budget.recordsLeft
	strictProbeCap := !budget.allowOversizedFirst()
	if probeMaxRecords > codexDrainPollMaxRecords {
		probeMaxRecords = codexDrainPollMaxRecords
	}
	if probeMaxBytes <= 0 || probeMaxRecords <= 0 || (strictProbeCap && probeMaxBytes < 128<<10 && len(chunkEnds) > 0) {
		if len(chunkEnds) > 0 && startOffset > fenceCoord.offsetEnd {
			vc := 0
			if reusedSaved {
				vc = len(chunkEnds)
			}
			messages.Resolution = &codexResolutionProbe{
				TurnKey:             turnKey,
				FileID:              expectedFileID,
				FenceOffset:         fenceCoord.offsetEnd,
				ScanOffset:          startOffset,
				ScanPrefixSHA:       startPrefix,
				ScanTailSHA:         startTail,
				ScanTurnSeq:         simSeq,
				ChunkEnds:           chunkEnds,
				ChunkSHAs:           chunkSHAs,
				PairEligible:        pair.eligible,
				PairEventKey:        pair.eventKey,
				PairModelOff:        pair.modelOff,
				PairHasModel:        pair.hasModel,
				PairTimeNS:          pair.timeNS,
				PairHasTime:         pair.hasTime,
				VerifiedChunks:      vc,
				PrefixNeedsReverify: vc == len(chunkEnds) && vc > 0,
			}
		}
		return codexBoundaryHit{}, nil, false, true
	}

	hitBudgetInProbe := false
	lastAcceptedOff := startOffset
	lastAcceptedPre := startPrefix
	lastAcceptedTail := startTail
	lastAcceptedSHA := ""
	foundBoundary := false
	var foundHit codexBoundaryHit
	var foundPair *codexImmediatePairHit
	prevPre := startPrefix
	prevTail = startTail
	probeSeq := simSeq
	var recCharged int64
	res, err := collector.ProbeJSONLPageStrict(
		ctx, path, expectedFileID,
		startOffset, 0, startPrefix, startTail,
		probeMaxBytes, probeMaxRecords, strictProbeCap,
		func(rec collector.Record) bool {
			recLen := rec.EndOffset - rec.Offset
			if !budget.spendRecordLargePermitted(recLen) {
				hitBudgetInProbe = true
				return false
			}
			recCharged += recLen
			object, ok := decodeObject(rec.Line)
			if ok {
				if nextKey, changed := codexNextTurnKey(object, turnKey, &probeSeq); changed && nextKey != turnKey {
					foundBoundary = true
					foundHit = codexExtractBoundaryHit(rec, object, prevPre, prevTail, nextKey, probeSeq, nil, nil)
					return false
				}
				if pair.step(rec, object, turnKey) {
					foundPair = &codexImmediatePairHit{
						canonRec:   rec,
						modelOff:   pair.modelOff,
						hasModel:   pair.hasModel,
						modelVal:   pair.modelVal,
						lastTimeNS: pair.timeNS,
						hasTime:    pair.hasTime,
					}
					return false
				}
			}
			prevPre = rec.PrefixSHA256
			prevTail = rec.TailSHA256
			lastAcceptedOff = rec.EndOffset
			lastAcceptedPre = rec.PrefixSHA256
			lastAcceptedTail = rec.TailSHA256
			lastAcceptedSHA = rec.PrefixRangeSHA256
			return true
		},
	)
	if extra := res.RawBytesRead - recCharged; extra > 0 {
		budget.chargeRawBytes(extra)
	}
	if err != nil {
		return codexBoundaryHit{}, nil, false, false
	}
	if res.Rewritten {
		messages.clearResolution()
		if reusedSaved {
			return codexBoundaryHit{}, nil, false, true
		}
		return codexBoundaryHit{}, nil, false, hasMorePages
	}
	if foundPair != nil {
		if prefixSkippedThisPoll {
			// P1-R18a: Speculative discovery found a matching canonical while
			// prefix verification was skipped! Do NOT emit across an unverified
			// prefix AND do NOT drop the candidate: persist its exact
			// coordinate/digest and reset VerifiedChunks = 0 so the next poll
			// proves [FenceOffset, startOffset) against current content before
			// granting authority to emit the pair!
			// Also check if [FenceOffset, startOffset) can be verified right
			// now inside remaining budget (e.g. short candidate + small prefix).
			if len(chunkEnds) > 0 && chunkEnds[len(chunkEnds)-1]-fenceCoord.offsetEnd <= budget.bytesLeft {
				vIdx := 0
				okVer, hitBud := codexVerifyRangeChunksIncremental(
					ctx, path, expectedFileID, fenceCoord.offsetEnd,
					chunkEnds, chunkSHAs, &vIdx, budget,
				)
				if !hitBud && okVer {
					messages.clearResolution()
					return codexBoundaryHit{}, foundPair, false, false
				}
				if !hitBud && !okVer {
					messages.clearResolution()
					return codexBoundaryHit{}, nil, false, true
				}
			}
			messages.Resolution = &codexResolutionProbe{
				TurnKey:                 turnKey,
				FileID:                  expectedFileID,
				FenceOffset:             fenceCoord.offsetEnd,
				ScanOffset:              startOffset,
				ScanPrefixSHA:           startPrefix,
				ScanTailSHA:             startTail,
				ScanTurnSeq:             simSeq,
				ChunkEnds:               chunkEnds,
				ChunkSHAs:               chunkSHAs,
				PairEligible:            pair.eligible,
				PairEventKey:            pair.eventKey,
				PairModelOff:            pair.modelOff,
				PairHasModel:            pair.hasModel,
				PairTimeNS:              pair.timeNS,
				PairHasTime:             pair.hasTime,
				VerifiedChunks:          0,
				PrefixNeedsReverify:     false,
				CandidateOffset:         foundPair.canonRec.Offset,
				CandidateEndOff:         foundPair.canonRec.EndOffset,
				CandidatePrefixSHA:      foundPair.canonRec.PrefixSHA256,
				CandidateTailSHA:        foundPair.canonRec.TailSHA256,
				CandidateChunkSHA:       lineSHA256(foundPair.canonRec.Line),
				CandidateModelOff:       foundPair.modelOff,
				CandidateHasModel:       foundPair.hasModel,
				CandidateTimeNS:         foundPair.lastTimeNS,
				CandidateHasTime:        foundPair.hasTime,
				CandidatePrefixVerified: false,
			}
			return codexBoundaryHit{}, nil, false, true
		}
		messages.clearResolution()
		return codexBoundaryHit{}, foundPair, false, false
	}
	if foundBoundary {
		if prefixSkippedThisPoll {
			// P1-R17a / P1-R18a: Never commit a boundary discovered on a poll
			// that skipped prefix verification without re-verifying
			// [FenceOffset, startOffset) first! Carry the discovered boundary's
			// exact proof chunks in PendingBoundary AND reset VerifiedChunks = 0
			// so the next poll verifies [FenceOffset, startOffset) against
			// current content and commits PendingBoundary ONLY if the prefix is
			// still intact!
			prefixEnds := append([]int64(nil), chunkEnds...)
			prefixSHAs := append([]string(nil), chunkSHAs...)
			if res.NextOffset > startOffset && res.RangeSHA256 != "" {
				chunkEnds = append(chunkEnds, res.NextOffset)
				chunkSHAs = append(chunkSHAs, res.RangeSHA256)
			}
			foundHit.rangeChunkEnds = chunkEnds
			foundHit.rangeChunkSHAs = chunkSHAs
			messages.Resolution = &codexResolutionProbe{
				TurnKey:        turnKey,
				FileID:         expectedFileID,
				FenceOffset:    fenceCoord.offsetEnd,
				ScanOffset:     startOffset,
				ScanPrefixSHA:  startPrefix,
				ScanTailSHA:    startTail,
				ScanTurnSeq:    simSeq,
				ChunkEnds:      prefixEnds,
				ChunkSHAs:      prefixSHAs,
				PairEligible:   false,
				PairEventKey:   pair.eventKey,
				PairModelOff:   pair.modelOff,
				PairHasModel:   pair.hasModel,
				PairTimeNS:     pair.timeNS,
				PairHasTime:    pair.hasTime,
				VerifiedChunks: 0,
				PendingBoundary: &codexPendingBoundary{
					StartOffset:    foundHit.startOffset,
					EndOffset:      foundHit.endOffset,
					PrevPrefix:     foundHit.prevPrefix,
					PrevTail:       foundHit.prevTail,
					EndPrefix:      foundHit.endPrefix,
					EndTail:        foundHit.endTail,
					NextTurnKey:    foundHit.nextTurnKey,
					NextTurnSeq:    foundHit.nextTurnSeq,
					ModelOffset:    foundHit.modelOffset,
					HasModel:       foundHit.hasModel,
					OccurredAtNS:   foundHit.occurredAtNS,
					HasTime:        foundHit.hasTime,
					RangeChunkEnds: append([]int64(nil), chunkEnds...),
					RangeChunkSHAs: append([]string(nil), chunkSHAs...),
				},
			}
			return codexBoundaryHit{}, nil, false, true
		}
		// Bind the exact single-pass RangeSHA256 from this ProbeJSONLPageBounded
		// call directly into foundHit (P2-R9e: NEVER re-hash from disk!).
		if res.NextOffset > startOffset && res.RangeSHA256 != "" {
			chunkEnds = append(chunkEnds, res.NextOffset)
			chunkSHAs = append(chunkSHAs, res.RangeSHA256)
		}
		foundHit.rangeChunkEnds = chunkEnds
		foundHit.rangeChunkSHAs = chunkSHAs
		messages.clearResolution()
		return foundHit, nil, true, false
	}
	if !res.More && !hitBudgetInProbe {
		if prefixSkippedThisPoll {
			// P1-R17a: The poll reached EOF after skipping prefix verification
			// (only to advance past a >2 MiB line). Do NOT conclude the turn
			// is open without re-verifying [FenceOffset, startOffset) — an
			// in-place boundary edit in the prefix could have closed the turn!
			messages.Resolution = &codexResolutionProbe{
				TurnKey:        turnKey,
				FileID:         expectedFileID,
				FenceOffset:    fenceCoord.offsetEnd,
				ScanOffset:     startOffset,
				ScanPrefixSHA:  startPrefix,
				ScanTailSHA:    startTail,
				ScanTurnSeq:    simSeq,
				ChunkEnds:      chunkEnds,
				ChunkSHAs:      chunkSHAs,
				PairEligible:   false,
				PairEventKey:   pair.eventKey,
				PairModelOff:   pair.modelOff,
				PairHasModel:   pair.hasModel,
				PairTimeNS:     pair.timeNS,
				PairHasTime:    pair.hasTime,
				VerifiedChunks: 0,
			}
			return codexBoundaryHit{}, nil, false, true
		}
		messages.clearResolution()
		return codexBoundaryHit{}, nil, false, false
	}
	nextOff := res.NextOffset
	nextPre := res.PrefixSHA256
	nextTail := res.TailSHA256
	nextRangeSHA := res.RangeSHA256
	if hitBudgetInProbe {
		nextOff = lastAcceptedOff
		nextPre = lastAcceptedPre
		nextTail = lastAcceptedTail
		nextRangeSHA = lastAcceptedSHA
	}
	// P2-R15d: Even when ProbeJSONLPageStrict returned 0 records (e.g., a page
	// of whitespace-only lines), res.NextOffset > startOffset with exact
	// res.RangeSHA256 MUST be appended so discovery advances every poll!
	if nextOff > startOffset && nextRangeSHA != "" {
		chunkEnds = append(chunkEnds, nextOff)
		chunkSHAs = append(chunkSHAs, nextRangeSHA)
	}
	// P2-R16d / P1-R18a: When ProbeJSONLPageStrict made zero forward progress
	// (nextOff == startOffset) because strictProbeCap rejected a valid >2 MiB
	// next line, OR when the saved prefix exceeds 1 MiB, persist
	// VerifiedChunks = len(chunkEnds) WITH PrefixNeedsReverify = true so the
	// next fresh poll can advance discovery across the next chunk WITHOUT ever
	// trusting stale PairEligible or committing a boundary without current
	// content proof!
	nextVerifiedChunks := 0
	nextPrefixNeedsReverify := false
	if len(chunkEnds) > 0 && nextOff == startOffset && !prefixSkippedThisPoll {
		nextVerifiedChunks = len(chunkEnds)
		nextPrefixNeedsReverify = true
	} else if len(chunkEnds) > 0 && chunkEnds[len(chunkEnds)-1]-fenceCoord.offsetEnd > codexDrainPollMaxBytes/2 {
		// P1-R18a: When a progressing probe skips re-verifying a >1 MiB saved
		// prefix on the next poll to keep discovery moving, ALWAYS set
		// PrefixNeedsReverify = true so stale PairEligible or boundaries can
		// NEVER commit without current content proof over [FenceOffset, ScanOffset)!
		// Keeping VerifiedChunks = len(chunkEnds) even on subsequent
		// prefixSkippedThisPoll steps lets multi-MiB blank/padded turns finish
		// discovery in O(N/2MiB) polls instead of O(N^2), and then re-verifies
		// the full prefix ONCE before committing PendingBoundary or Candidate!
		nextVerifiedChunks = len(chunkEnds)
		nextPrefixNeedsReverify = true
	}
	messages.Resolution = &codexResolutionProbe{
		TurnKey:             turnKey,
		FileID:              expectedFileID,
		FenceOffset:         fenceCoord.offsetEnd,
		ScanOffset:          nextOff,
		ScanPrefixSHA:       nextPre,
		ScanTailSHA:         nextTail,
		ScanTurnSeq:         probeSeq,
		ChunkEnds:           chunkEnds,
		ChunkSHAs:           chunkSHAs,
		PairEligible:        pair.eligible,
		PairEventKey:        pair.eventKey,
		PairModelOff:        pair.modelOff,
		PairHasModel:        pair.hasModel,
		PairTimeNS:          pair.timeNS,
		PairHasTime:         pair.hasTime,
		VerifiedChunks:      nextVerifiedChunks,
		PrefixNeedsReverify: nextPrefixNeedsReverify,
	}
	return codexBoundaryHit{}, nil, false, true
}

func codexNextTurnKey(object jsonObject, currentTurnKey string, turnSeq *int) (string, bool) {
	currentTurnKey = normalizeCodexTurnKey(currentTurnKey)
	switch fieldString(object, "type") {
	case "turn_context":
		payload := nested(object, "payload")
		if tid := firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id")); tid != "" {
			next := opaqueKey("turn", tid)
			return next, next != currentTurnKey
		}
		*turnSeq++
		next := opaqueKey("turnseq", itoa(*turnSeq))
		return next, next != currentTurnKey
	case "event_msg":
		payload := nested(object, "payload")
		if payload != nil && fieldString(payload, "type") == "task_started" && fieldString(payload, "turn_id") != "" {
			next := opaqueKey("turn", fieldString(payload, "turn_id"))
			return next, next != currentTurnKey
		}
	}
	return currentTurnKey, false
}

func codexCanonicalMirrorKey(object jsonObject, turnKey string) (string, bool) {
	if fieldString(object, "type") != "response_item" {
		return "", false
	}
	payload := nested(object, "payload")
	if payload == nil || fieldString(payload, "type") != "message" {
		return "", false
	}
	role := fieldString(payload, "role")
	if role != "user" && role != "assistant" {
		return "", false
	}
	text := contentText(fieldRaw(payload, "content"))
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	return codexMirrorKey(turnKey, role, text), true
}

func codexEventMirrorKey(object jsonObject, turnKey string) (pairKey, role, text string, ok bool) {
	if fieldString(object, "type") != "event_msg" {
		return "", "", "", false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return "", "", "", false
	}
	switch fieldString(payload, "type") {
	case "user_message":
		role = "user"
	case "agent_message":
		role = "assistant"
	default:
		return "", "", "", false
	}
	text = fieldString(payload, "message")
	if strings.TrimSpace(text) == "" {
		text = contentText(fieldRaw(payload, "content"))
	}
	if strings.TrimSpace(text) == "" {
		return "", "", "", false
	}
	return codexMirrorKey(turnKey, role, text), role, text, true
}
