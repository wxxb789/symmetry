package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexApplySessionMetaAtOffset applies session_meta git.branch at metaOffset
// ONLY when its checkpoint commits (P2-R10e).
func codexApplySessionMetaAtOffset(path, expectedFileID string, metaOffset int64, session *collector.CollectedSession) {
	if path == "" || metaOffset < 0 || session == nil {
		return
	}
	line, err := readRecordAt(path, metaOffset, expectedFileID)
	if err != nil {
		return
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "session_meta" {
		return
	}
	if git := nested(nested(object, "payload"), "git"); git != nil {
		if branch := fieldString(git, "branch"); branch != "" {
			session.GitBranch = branch
		}
	}
}

type codexImmediatePairHit struct {
	canonRec   collector.Record
	modelOff   int64
	hasModel   bool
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

	if rp := messages.Resolution; rp != nil &&
		rp.TurnKey == turnKey &&
		rp.FenceOffset == fenceCoord.offsetEnd &&
		(expectedFileID == "" || rp.FileID == "" || rp.FileID == expectedFileID) &&
		rp.ScanOffset >= scanCoord.offsetEnd &&
		len(rp.ChunkEnds) > 0 && len(rp.ChunkEnds) == len(rp.ChunkSHAs) &&
		rp.ChunkEnds[len(rp.ChunkEnds)-1] == rp.ScanOffset {
		// Verify ALL previously probed chunks from FenceOffset in ONE unbroken
		// atomic VerifyFileRangeChunks call (no VerifyIdx skipping earlier
		// polls' ranges without a shared generation guarantee, P2-R9e!), while
		// charging the verified bytes against the shared poll budget (P2-R10b).
		okVer, hitBud := codexVerifyRangeChunksBounded(path, expectedFileID, fenceCoord.offsetEnd, rp.ChunkEnds, rp.ChunkSHAs, budget)
		if hitBud {
			// Budget exhausted before verifying saved chunks: keep rp intact
			// and yield with More=true (P2-R10b: never confuse budget with mismatch).
			return codexBoundaryHit{}, nil, false, true
		}
		if !okVer {
			messages.clearResolution()
			return codexBoundaryHit{}, nil, false, true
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

	// P2-R10b: Enforce shared pollBudget strictly BEFORE ProbeJSONLPageBounded
	// without replenishing it mid-poll.
	// Explicit immutable-generation policy: when verifying a >2 MiB saved probe
	// prefix consumed budget.bytesLeft on poll entry (0 probe records read yet),
	// allow ONE bounded probe page (at most codexDrainPollMaxRecords /
	// codexDrainPollMaxBytes) so multi-MiB turns (>65k no-ops or 8 MiB lines)
	// make guaranteed forward progress across polls instead of stalling forever!
	probeMaxBytes := budget.bytesLeft
	probeMaxRecords := budget.recordsLeft
	oversizedVerifyAdvance := reusedSaved && probeMaxBytes <= 0 && budget.recordsConsumed == 0
	if oversizedVerifyAdvance {
		probeMaxBytes = codexDrainPollMaxBytes
		probeMaxRecords = codexDrainPollMaxRecords
	}
	if probeMaxRecords > codexDrainPollMaxRecords {
		probeMaxRecords = codexDrainPollMaxRecords
	}
	if probeMaxBytes <= 0 || probeMaxRecords <= 0 {
		if len(chunkEnds) > 0 && startOffset > fenceCoord.offsetEnd {
			messages.Resolution = &codexResolutionProbe{
				TurnKey:       turnKey,
				FileID:        expectedFileID,
				FenceOffset:   fenceCoord.offsetEnd,
				ScanOffset:    startOffset,
				ScanPrefixSHA: startPrefix,
				ScanTailSHA:   startTail,
				ScanTurnSeq:   simSeq,
				ChunkEnds:     chunkEnds,
				ChunkSHAs:     chunkSHAs,
				PairEligible:  pair.eligible,
				PairEventKey:  pair.eventKey,
				PairModelOff:  pair.modelOff,
				PairHasModel:  pair.hasModel,
				PairTimeNS:    pair.timeNS,
				PairHasTime:   pair.hasTime,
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
	res, err := collector.ProbeJSONLPageBounded(
		ctx, path, expectedFileID,
		startOffset, 0, startPrefix, startTail,
		probeMaxBytes, probeMaxRecords,
		func(rec collector.Record) bool {
			if oversizedVerifyAdvance {
				budget.recordsConsumed++
				budget.bytesConsumed += rec.EndOffset - rec.Offset
			} else if !budget.spendRecordLargePermitted(rec.EndOffset - rec.Offset) {
				hitBudgetInProbe = true
				return false
			}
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
		messages.clearResolution()
		return codexBoundaryHit{}, foundPair, false, false
	}
	if foundBoundary {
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
	if nextOff > startOffset && nextRangeSHA != "" {
		chunkEnds = append(chunkEnds, nextOff)
		chunkSHAs = append(chunkSHAs, nextRangeSHA)
	}
	messages.Resolution = &codexResolutionProbe{
		TurnKey:       turnKey,
		FileID:        expectedFileID,
		FenceOffset:   fenceCoord.offsetEnd,
		ScanOffset:    nextOff,
		ScanPrefixSHA: nextPre,
		ScanTailSHA:   nextTail,
		ScanTurnSeq:   probeSeq,
		ChunkEnds:     chunkEnds,
		ChunkSHAs:     chunkSHAs,
		PairEligible:  pair.eligible,
		PairEventKey:  pair.eventKey,
		PairModelOff:  pair.modelOff,
		PairHasModel:  pair.hasModel,
		PairTimeNS:    pair.timeNS,
		PairHasTime:   pair.hasTime,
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

// codexInitClosedDrain builds a codexClosedTurnDrain for [fenceCoord, hit),
// using ONLY the single-pass discovery-bound content proof carried in hit
// (NEVER re-hashing [FenceOffset, BoundaryEndOff) from disk, P2-R9e!),
// restoring intact B1Ack progress AND its immutable PreFenceProofs snapshot
// when available (P1-R9b, P1-R12a), and encoding zero timestamps safely without
// UnixNano() wrap (P2-R10f).
func codexInitClosedDrain(
	ref collector.SourceRef,
	expectedFileID string,
	fenceCoord codexCheckpointCoord,
	hit codexBoundaryHit,
	turnKey string,
	lastTime time.Time,
	modelOffset int64,
	hasModelOffset bool,
	foreign bool,
	ownSessionKey string,
	messages *messageLedger,
	budget *codexPollBudget,
	skipRangeVerify bool,
) (drain *codexClosedTurnDrain, ok bool, hitBudget bool) {
	var rangeEnds []int64
	var rangeSHAs []string
	if ref.Path != "" {
		// P2-R9e: Require discovery-bound content proof covering exactly
		// [fenceCoord.offsetEnd, hit.endOffset). Verify the file STILL matches
		// that exact discovery proof (rejecting any equal-length same-mtime swap
		// between discovery and drain initialization!).
		if len(hit.rangeChunkEnds) == 0 || len(hit.rangeChunkEnds) != len(hit.rangeChunkSHAs) ||
			hit.rangeChunkEnds[len(hit.rangeChunkEnds)-1] != hit.endOffset {
			return nil, false, false
		}
		if !skipRangeVerify {
			okVer, verHitBud := codexVerifyRangeChunksBounded(ref.Path, expectedFileID, fenceCoord.offsetEnd, hit.rangeChunkEnds, hit.rangeChunkSHAs, budget)
			if verHitBud {
				return nil, false, true
			}
			if !okVer {
				return nil, false, false
			}
		}
		rangeEnds = append([]int64(nil), hit.rangeChunkEnds...)
		rangeSHAs = append([]string(nil), hit.rangeChunkSHAs...)
	}
	fenceTimeNS, fenceHasTime := codexEncodeTime(lastTime)
	b1SubOff := fenceCoord.offsetEnd
	b1SubPre := fenceCoord.prefixSHA
	b1SubTail := fenceCoord.tailSHA
	b1TimeNS, b1HasTime := fenceTimeNS, fenceHasTime
	b1ModelOff, b1HasModel := modelOffset, hasModelOffset
	b1Foreign, b1OwnKey := foreign, ownSessionKey
	b1MetaOff, b1HasMeta := int64(0), false
	b1CanonOff, b1CanonPre, b1CanonTail := int64(0), "", ""
	var b1CanonEnds []int64
	var b1CanonSHAs []string
	b1CanonAcked := false
	// P1-R12a: Snapshot PreFenceProofs ONCE and preserve it immutably across
	// B1 recovery/resume (NEVER reconstruct from mutated PublishedEvents!).
	preFenceProofs := messages.snapshotPreFenceProofs(turnKey)

	if ack := messages.B1Ack; ack != nil &&
		ack.TurnKey == turnKey &&
		ack.FenceOffset == fenceCoord.offsetEnd &&
		ack.CanonDrainOffset > fenceCoord.offsetEnd &&
		ack.CanonDrainOffset <= hit.startOffset &&
		(expectedFileID == "" || ack.FileID == "" || ack.FileID == expectedFileID) {
		okAck, hitBud := codexVerifyRangeChunksBounded(ref.Path, expectedFileID, ack.FenceOffset, ack.ChunkEnds, ack.ChunkSHAs, budget)
		if hitBud {
			return nil, false, true
		}
		if okAck && !hitBud {
			b1SubOff = ack.CanonDrainOffset
			b1SubPre = ack.CanonPrefixSHA
			b1SubTail = ack.CanonTailSHA
			b1TimeNS, b1HasTime = ack.LastTimeNano, ack.HasLastTime
			b1ModelOff, b1HasModel = ack.ModelOffset, ack.HasModelOffset
			b1Foreign, b1OwnKey = ack.Foreign, ack.OwnSessionKey
			b1MetaOff, b1HasMeta = ack.MetaOffset, ack.HasMetaOffset
			b1CanonOff, b1CanonPre, b1CanonTail = ack.CanonDrainOffset, ack.CanonPrefixSHA, ack.CanonTailSHA
			b1CanonEnds = append([]int64(nil), ack.ChunkEnds...)
			b1CanonSHAs = append([]string(nil), ack.ChunkSHAs...)
			b1CanonAcked = true
			if ack.PreFenceProofs != nil {
				preFenceProofs = maps.Clone(ack.PreFenceProofs)
			}
		}
	}
	messages.clearB1Ack()
	return &codexClosedTurnDrain{
		TurnKey:            turnKey,
		FileID:             expectedFileID,
		FenceOffset:        fenceCoord.offsetEnd,
		FencePrefixSHA:     fenceCoord.prefixSHA,
		FenceTailSHA:       fenceCoord.tailSHA,
		BoundaryOffset:     hit.startOffset,
		BoundaryPrefix:     hit.prevPrefix,
		BoundaryTail:       hit.prevTail,
		BoundaryEndOff:     hit.endOffset,
		BoundaryEndPrefix:  hit.endPrefix,
		BoundaryEndTail:    hit.endTail,
		BoundaryTurnKey:    hit.nextTurnKey,
		BoundaryTurnSeq:    hit.nextTurnSeq,
		BoundaryModelOff:   hit.modelOffset,
		BoundaryHasModel:   hit.hasModel,
		BoundaryTimeNano:   hit.occurredAtNS,
		BoundaryHasTime:    hit.hasTime,
		RangeChunkEnds:     rangeEnds,
		RangeChunkSHAs:     rangeSHAs,
		Phase:              codexDrainPhaseCanonicals,
		SubOffset:          b1SubOff,
		SubPrefixSHA:       b1SubPre,
		SubTailSHA:         b1SubTail,
		LastTimeUnixNano:   b1TimeNS,
		HasLastTime:        b1HasTime,
		LastConsumedTimeNS: b1TimeNS,
		HasLastConsumedTS:  b1HasTime,
		ModelOffset:        b1ModelOff,
		HasModelOffset:     b1HasModel,
		Foreign:            b1Foreign,
		OwnSessionKey:      b1OwnKey,
		MetaOffset:         b1MetaOff,
		HasMetaOffset:      b1HasMeta,
		FenceLastTimeNano:  fenceTimeNS,
		FenceHasLastTime:   fenceHasTime,
		FenceModelOffset:   modelOffset,
		FenceHasModel:      hasModelOffset,
		FenceForeign:       foreign,
		FenceOwnSession:    ownSessionKey,
		PreFenceProofs:     preFenceProofs,
		CanonDrainOffset:   b1CanonOff,
		CanonDrainPrefix:   b1CanonPre,
		CanonDrainTail:     b1CanonTail,
		CanonChunkEnds:     b1CanonEnds,
		CanonChunkSHAs:     b1CanonSHAs,
		CanonAcked:         b1CanonAcked,
	}, true, false
}

func codexFinishClosedTurnDrain(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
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
	endTime time.Time,
	drafts *[]collector.TurnDraft,
	currentCont func() codexContinuation,
) codexCheckpointCoord {
	closedTurnKey := *turnKey
	var preCommitSessionSnap *collector.CollectedSession
	if session != nil {
		copied := *session
		preCommitSessionSnap = &copied
	}
	if len(messages.PendingQueue) > 0 {
		flushed := messages.popPending(closedTurnKey, true)
		flushCodexDeferred(
			flushed, fenceCoord, closedTurnKey, messages, nil,
			func(pf pendingFallbackEvent) string { return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256 },
			ref, expectedFileID, endTime, preCommitSessionSnap, currentCont, drafts,
		)
	}
	if drain.HasMetaOffset && ref.Path != "" {
		codexApplySessionMetaAtOffset(ref.Path, expectedFileID, drain.MetaOffset, session)
	}
	if drain.OwnSessionKey != "" {
		*ownSessionKey = drain.OwnSessionKey
		*foreign = drain.Foreign
	}
	if drain.HasModelOffset {
		*modelOffset = drain.ModelOffset
		*hasModelOffset = true
		if ref.Path != "" {
			if m := reconstructCodexModel(ref.Path, drain.ModelOffset, expectedFileID); m != "" {
				*model = m
			}
		}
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
	// P2-R12c: When the boundary record itself is untimestamped, inherit the
	// latest nonzero timestamp observed on ANY consumed record in the turn
	// (including unknown top-level records), never dropping it for the last
	// emitted event's earlier timestamp.
	if drain.BoundaryHasTime {
		*lastTime = codexDecodeTime(drain.BoundaryTimeNano, true)
	} else if drain.HasLastConsumedTS {
		*lastTime = codexDecodeTime(drain.LastConsumedTimeNS, true)
	} else {
		*lastTime = endTime
	}
	messages.clearClosedDrain()
	messages.clearResolution()
	messages.clearB1Ack()
	messages.clearReliedRange()
	messages.OverflowFencedKey = ""
	if messages.PublishedTurnKey == normalizeCodexTurnKey(closedTurnKey) {
		clear(messages.PublishedEvents)
		messages.PublishedTurnKey = ""
	}
	return boundaryCoord
}

// codexReconstructB2Chunk reconstructs chunk event drafts strictly within the
// shared poll budget (P2-R10b).
func codexReconstructB2Chunk(
	ctx context.Context,
	path, expectedFileID string,
	drain *codexClosedTurnDrain,
	closedTurnKey string,
	prog *codexDrainChunkProgress,
	budget *codexPollBudget,
) (out []codexChunkEvent, aborted bool, hitBudget bool) {
	if path == "" {
		return nil, true, false
	}
	curTime := codexDecodeTime(prog.ChunkBaseTS, prog.ChunkBaseHasTS)
	curModel := ""
	curModelOff := prog.ChunkBaseMod
	curHasModel := prog.ChunkBaseHasM
	if prog.ChunkBaseHasM {
		curModel = reconstructCodexModel(path, prog.ChunkBaseMod, expectedFileID)
	}
	curForeign := prog.ChunkBaseFor
	curOwnKey := prog.ChunkBaseOwn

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
	for curOff < prog.ChunkEndOff {
		if budget != nil && (budget.recordsLeft <= 0 || budget.bytesLeft <= 0) {
			budget.exhausted = true
			return nil, false, true
		}
		maxB := int64(codexDrainPollMaxBytes)
		maxR := codexDrainPollMaxRecords
		if budget != nil {
			maxB = budget.bytesLeft
			maxR = budget.recordsLeft
		}
		if maxB <= 0 || maxR <= 0 {
			if budget != nil {
				budget.exhausted = true
			}
			return nil, false, true
		}
		res, err := collector.ProbeJSONLPageBounded(
			ctx, path, expectedFileID,
			curOff, prog.ChunkEndOff, curPre, curTail,
			maxB, maxR,
			func(rec collector.Record) bool {
				if budget != nil && !budget.spendRecord(rec.EndOffset-rec.Offset) {
					return false
				}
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
						curModelOff = rec.Offset
						curHasModel = true
					}
				}
				if idx, want := wantedOffs[rec.Offset]; want {
					pairKey, roleStr, text, isEv := codexEventMirrorKey(object, closedTurnKey)
					resolved, validRole := roleOf(roleStr)
					if isEv && validRole {
						out[idx] = codexChunkEvent{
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
						}
						filled++
					}
				}
				return true
			},
		)
		if err != nil || res.Rewritten {
			return nil, true, false
		}
		if budget != nil && budget.exhausted && res.NextOffset < prog.ChunkEndOff {
			return nil, false, true
		}
		if res.NextOffset <= curOff {
			return nil, true, false
		}
		curOff = res.NextOffset
		curPre = res.PrefixSHA256
		curTail = res.TailSHA256
		if !res.More {
			break
		}
	}
	if filled != len(prog.EventOffsets) {
		return nil, true, false
	}
	return out, false, false
}
