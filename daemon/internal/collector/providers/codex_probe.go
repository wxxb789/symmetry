package providers

import (
	"context"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexEncodeTime / codexDecodeTime preserve zero time.Time explicitly so
// untimestamped sessions never serialize zero time through UnixNano() (which
// wraps to year 1754, P2-R10f).
func codexEncodeTime(t time.Time) (int64, bool) {
	if t.IsZero() {
		return 0, false
	}
	return t.UnixNano(), true
}

func codexDecodeTime(nano int64, ok bool) time.Time {
	if !ok {
		return time.Time{}
	}
	return time.Unix(0, nano).UTC()
}

func codexHashRangeChunks(path, expectedFileID string, start, end int64) ([]int64, []string, bool) {
	if path == "" || end <= start {
		return nil, nil, true
	}
	var ends []int64
	var shas []string
	cur := start
	for cur < end {
		d, next, ok, err := collector.HashFileRangeChunk(path, expectedFileID, cur, end, codexDrainPollMaxBytes)
		if err != nil || !ok || next <= cur {
			return nil, nil, false
		}
		ends = append(ends, next)
		shas = append(shas, d)
		cur = next
	}
	return ends, shas, true
}

// codexVerifyRangeChunks verifies content digests of [start, chunkEnds[len-1])
// strictly by content (never mtime).
func codexVerifyRangeChunks(path, expectedFileID string, start int64, chunkEnds []int64, chunkSHAs []string) bool {
	ok, err := collector.VerifyFileRangeChunks(path, expectedFileID, start, chunkEnds, chunkSHAs)
	return err == nil && ok
}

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

// codexTrySamePageImmediatePair restores P2-R11a last-turn liveness: when the
// file ends at (or within the current page contains) an immediately paired
// sequence `event(X), [same-turn turn_context / non-event no-ops], canonical(X)`
// with NO other unmatched overflow events and NO distinct turn boundary, it
// pairs event(X) with canonical(X) directly and emits the single native
// canonical(X) turn at canonical(X)'s exact verified record offset.
func codexTrySamePageImmediatePair(
	records []collector.Record,
	eventIdx int,
	eventKey string,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
) (canonIdx int, matched bool) {
	if eventIdx < 0 || eventIdx >= len(records) {
		return -1, false
	}
	turnKey = normalizeCodexTurnKey(turnKey)
	if messages != nil && messages.snapshotPreFenceProofs(turnKey)[eventKey] > 0 {
		return -1, false
	}
	simSeq := turnSeq
	for i := eventIdx + 1; i < len(records); i++ {
		obj, ok := decodeObject(records[i].Line)
		if !ok {
			continue
		}
		if nextKey, changed := codexNextTurnKey(obj, turnKey, &simSeq); changed && nextKey != turnKey {
			return -1, false
		}
		switch fieldString(obj, "type") {
		case "session_meta", "compacted", "compaction":
			return -1, false
		case "event_msg":
			if _, _, _, isEv := codexEventMirrorKey(obj, turnKey); isEv {
				return -1, false
			}
		case "response_item":
			payload := nested(obj, "payload")
			if payload == nil {
				continue
			}
			if fieldString(payload, "type") != "message" {
				return -1, false
			}
			cKey, isCanon := codexCanonicalMirrorKey(obj, turnKey)
			if !isCanon {
				continue
			}
			if cKey == eventKey {
				return i, true
			}
			return -1, false
		}
	}
	return -1, false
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
}

func codexExtractBoundaryHit(rec collector.Record, object jsonObject, prevPre, prevTail, nextKey string, nextSeq int) codexBoundaryHit {
	hit := codexBoundaryHit{
		startOffset: rec.Offset,
		endOffset:   rec.EndOffset,
		prevPrefix:  prevPre,
		prevTail:    prevTail,
		endPrefix:   rec.PrefixSHA256,
		endTail:     rec.TailSHA256,
		nextTurnKey: nextKey,
		nextTurnSeq: nextSeq,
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

func codexFindBoundaryInSlice(
	records []collector.Record,
	startIdx int,
	fenceCoord codexCheckpointCoord,
	turnKey string,
	turnSeq int,
) (codexBoundaryHit, bool) {
	simSeq := turnSeq
	prevPrefix := fenceCoord.prefixSHA
	prevTail := fenceCoord.tailSHA
	for i := startIdx; i < len(records); i++ {
		rec := records[i]
		object, ok := decodeObject(rec.Line)
		if ok {
			if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
				return codexExtractBoundaryHit(rec, object, prevPrefix, prevTail, nextKey, simSeq), true
			}
		}
		prevPrefix = rec.PrefixSHA256
		prevTail = rec.TailSHA256
	}
	return codexBoundaryHit{}, false
}

// codexAdvanceBoundaryProbe implements Phase A (content-verified resumable
// boundary probe): checks the current scan page first, then advances ONE
// bounded step across the file looking for a distinct turn-key boundary.
// Invariant (P2-R9e, P2-R10b): NEVER trusts mtime as content proof! Resuming
// past a previously probed interval [FenceOffset, ScanOffset) verifies every
// chunk of [FenceOffset, ScanOffset) against saved SHA-256 content digests
// within the per-poll byte budget before advancing further. Any equal-length
// same-mtime middle rewrite immediately fails content verification and restarts
// the probe cleanly from fenceCoord.
func codexAdvanceBoundaryProbe(
	ctx context.Context,
	records []collector.Record,
	startIdx int,
	fenceCoord codexCheckpointCoord,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
	path string,
	expectedFileID string,
	hasMorePages bool,
	scanCoord codexCheckpointCoord,
) (hit codexBoundaryHit, closed bool, probeMore bool) {
	turnKey = normalizeCodexTurnKey(turnKey)

	// 1. Check the remaining records of the current already-read scan page.
	if foundHit, found := codexFindBoundaryInSlice(records, startIdx, fenceCoord, turnKey, turnSeq); found {
		messages.clearResolution()
		return foundHit, true, false
	}

	// 2. At EOF (or synthetic memory-only call), the turn is genuinely open.
	if !hasMorePages || path == "" || scanCoord.offsetEnd <= 0 {
		messages.clearResolution()
		return codexBoundaryHit{}, false, false
	}

	// 3. Determine resume coordinate: verify previously skipped range strictly
	//    by content digests (never mtime) within the per-poll byte budget.
	startOffset := scanCoord.offsetEnd
	startPrefix := scanCoord.prefixSHA
	startTail := scanCoord.tailSHA
	simSeq := turnSeq
	for i := startIdx; i < len(records); i++ {
		if obj, ok := decodeObject(records[i].Line); ok {
			codexNextTurnKey(obj, turnKey, &simSeq)
		}
	}
	var chunkEnds []int64
	var chunkSHAs []string
	reusedSaved := false
	var probeMaxBytes int64 = codexDrainPollMaxBytes
	var probeMaxRecords int = codexDrainPollMaxRecords
	if rp := messages.Resolution; rp != nil &&
		rp.TurnKey == turnKey &&
		rp.FenceOffset == fenceCoord.offsetEnd &&
		(expectedFileID == "" || rp.FileID == "" || rp.FileID == expectedFileID) &&
		rp.ScanOffset >= scanCoord.offsetEnd &&
		len(rp.ChunkEnds) > 0 && len(rp.ChunkEnds) == len(rp.ChunkSHAs) &&
		rp.ChunkEnds[len(rp.ChunkEnds)-1] == rp.ScanOffset {
		verifyBudget := int64(codexDrainPollMaxBytes)
		idx := rp.VerifyIdx
		if idx < 0 || idx > len(rp.ChunkEnds) {
			idx = 0
		}
		for idx < len(rp.ChunkEnds) {
			cStart := fenceCoord.offsetEnd
			if idx > 0 {
				cStart = rp.ChunkEnds[idx-1]
			}
			// Batch as many consecutive chunks as fit in verifyBudget into ONE
			// VerifyFileRangeChunks open/read call.
			batchEnd := idx
			batchBytes := int64(0)
			for batchEnd < len(rp.ChunkEnds) {
				segStart := fenceCoord.offsetEnd
				if batchEnd > 0 {
					segStart = rp.ChunkEnds[batchEnd-1]
				}
				segLen := rp.ChunkEnds[batchEnd] - segStart
				if batchEnd > idx && batchBytes+segLen > verifyBudget {
					break
				}
				batchBytes += segLen
				batchEnd++
			}
			okBatch, errBatch := collector.VerifyFileRangeChunks(path, expectedFileID, cStart, rp.ChunkEnds[idx:batchEnd], rp.ChunkSHAs[idx:batchEnd])
			if errBatch != nil || !okBatch {
				messages.clearResolution()
				return codexBoundaryHit{}, false, true
			}
			verifyBudget -= batchBytes
			idx = batchEnd
			if idx < len(rp.ChunkEnds) {
				rp.VerifyIdx = idx
				return codexBoundaryHit{}, false, true
			}
		}
		rp.VerifyIdx = 0
		startOffset = rp.ScanOffset
		startPrefix = rp.ScanPrefixSHA
		startTail = rp.ScanTailSHA
		simSeq = rp.ScanTurnSeq
		chunkEnds = append([]int64(nil), rp.ChunkEnds...)
		chunkSHAs = append([]string(nil), rp.ChunkSHAs...)
		reusedSaved = true
		// Keep probe step bounded inside the same per-poll byte budget.
		if verifyBudget < probeMaxBytes && verifyBudget > 0 {
			probeMaxBytes = verifyBudget
		}
	} else {
		ends, shas, okHash := codexHashRangeChunks(path, expectedFileID, fenceCoord.offsetEnd, scanCoord.offsetEnd)
		if !okHash {
			messages.clearResolution()
			return codexBoundaryHit{}, false, false
		}
		chunkEnds = ends
		chunkSHAs = shas
	}

	foundBoundary := false
	var foundHit codexBoundaryHit
	prevPre := startPrefix
	prevTail := startTail
	probeSeq := simSeq
	res, err := collector.ProbeJSONLPageBounded(
		ctx, path, expectedFileID,
		startOffset, 0, startPrefix, startTail,
		probeMaxBytes, probeMaxRecords,
		func(rec collector.Record) bool {
			object, ok := decodeObject(rec.Line)
			if ok {
				if nextKey, changed := codexNextTurnKey(object, turnKey, &probeSeq); changed && nextKey != turnKey {
					foundBoundary = true
					foundHit = codexExtractBoundaryHit(rec, object, prevPre, prevTail, nextKey, probeSeq)
					return false
				}
			}
			prevPre = rec.PrefixSHA256
			prevTail = rec.TailSHA256
			return true
		},
	)
	if err != nil {
		return codexBoundaryHit{}, false, false
	}
	if res.Rewritten {
		messages.clearResolution()
		if reusedSaved {
			return codexBoundaryHit{}, false, true
		}
		return codexBoundaryHit{}, false, hasMorePages
	}
	if foundBoundary {
		messages.clearResolution()
		return foundHit, true, false
	}
	if !res.More {
		messages.clearResolution()
		return codexBoundaryHit{}, false, false
	}
	if res.NextOffset > startOffset {
		newEnds, newSHAs, okHash := codexHashRangeChunks(path, expectedFileID, startOffset, res.NextOffset)
		if !okHash {
			messages.clearResolution()
			return codexBoundaryHit{}, false, true
		}
		chunkEnds = append(chunkEnds, newEnds...)
		chunkSHAs = append(chunkSHAs, newSHAs...)
	}
	messages.Resolution = &codexResolutionProbe{
		TurnKey:       turnKey,
		FileID:        expectedFileID,
		FenceOffset:   fenceCoord.offsetEnd,
		ScanOffset:    res.NextOffset,
		ScanPrefixSHA: res.PrefixSHA256,
		ScanTailSHA:   res.TailSHA256,
		ScanTurnSeq:   probeSeq,
		ChunkEnds:     chunkEnds,
		ChunkSHAs:     chunkSHAs,
		VerifyIdx:     0,
	}
	return codexBoundaryHit{}, false, true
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
// restoring intact B1Ack progress when available (P1-R9b) and encoding zero
// timestamps safely without UnixNano() wrap (P2-R10f).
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
) (*codexClosedTurnDrain, bool) {
	var rangeEnds []int64
	var rangeSHAs []string
	if ref.Path != "" {
		ends, shas, okHash := codexHashRangeChunks(ref.Path, expectedFileID, fenceCoord.offsetEnd, hit.endOffset)
		if !okHash {
			return nil, false
		}
		rangeEnds = ends
		rangeSHAs = shas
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
	if ack := messages.B1Ack; ack != nil &&
		ack.TurnKey == turnKey &&
		ack.FenceOffset == fenceCoord.offsetEnd &&
		ack.CanonDrainOffset > fenceCoord.offsetEnd &&
		ack.CanonDrainOffset <= hit.startOffset &&
		(expectedFileID == "" || ack.FileID == "" || ack.FileID == expectedFileID) &&
		codexVerifyRangeChunks(ref.Path, expectedFileID, ack.FenceOffset, ack.ChunkEnds, ack.ChunkSHAs) {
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
	}
	messages.clearB1Ack()
	return &codexClosedTurnDrain{
		TurnKey:           turnKey,
		FileID:            expectedFileID,
		FenceOffset:       fenceCoord.offsetEnd,
		FencePrefixSHA:    fenceCoord.prefixSHA,
		FenceTailSHA:      fenceCoord.tailSHA,
		BoundaryOffset:    hit.startOffset,
		BoundaryPrefix:    hit.prevPrefix,
		BoundaryTail:      hit.prevTail,
		BoundaryEndOff:    hit.endOffset,
		BoundaryEndPrefix: hit.endPrefix,
		BoundaryEndTail:   hit.endTail,
		BoundaryTurnKey:   hit.nextTurnKey,
		BoundaryTurnSeq:   hit.nextTurnSeq,
		BoundaryModelOff:  hit.modelOffset,
		BoundaryHasModel:  hit.hasModel,
		BoundaryTimeNano:  hit.occurredAtNS,
		BoundaryHasTime:   hit.hasTime,
		RangeChunkEnds:    rangeEnds,
		RangeChunkSHAs:    rangeSHAs,
		Phase:             codexDrainPhaseCanonicals,
		SubOffset:         b1SubOff,
		SubPrefixSHA:      b1SubPre,
		SubTailSHA:        b1SubTail,
		LastTimeUnixNano:  b1TimeNS,
		HasLastTime:       b1HasTime,
		ModelOffset:       b1ModelOff,
		HasModelOffset:    b1HasModel,
		Foreign:           b1Foreign,
		OwnSessionKey:     b1OwnKey,
		MetaOffset:        b1MetaOff,
		HasMetaOffset:     b1HasMeta,
		FenceLastTimeNano: fenceTimeNS,
		FenceHasLastTime:  fenceHasTime,
		FenceModelOffset:  modelOffset,
		FenceHasModel:     hasModelOffset,
		FenceForeign:      foreign,
		FenceOwnSession:   ownSessionKey,
		PreFenceProofs:    messages.snapshotPreFenceProofs(turnKey),
		CanonDrainOffset:  b1CanonOff,
		CanonDrainPrefix:  b1CanonPre,
		CanonDrainTail:    b1CanonTail,
		CanonChunkEnds:    b1CanonEnds,
		CanonChunkSHAs:    b1CanonSHAs,
		CanonAcked:        b1CanonAcked,
	}, true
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
	if len(messages.PendingQueue) > 0 {
		flushed := messages.popPending(closedTurnKey, true)
		flushCodexDeferred(
			flushed, fenceCoord, closedTurnKey, messages, nil,
			func(pf pendingFallbackEvent) string { return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256 },
			ref, expectedFileID, endTime, currentCont, drafts,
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
	if drain.BoundaryHasTime {
		*lastTime = codexDecodeTime(drain.BoundaryTimeNano, true)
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

func codexReconstructB2Chunk(
	path, expectedFileID string,
	drain *codexClosedTurnDrain,
	closedTurnKey string,
	prog *codexDrainChunkProgress,
) ([]codexChunkEvent, bool) {
	if path == "" {
		return nil, true
	}
	curTime := codexDecodeTime(drain.LastTimeUnixNano, drain.HasLastTime)
	curModel := ""
	if drain.HasModelOffset {
		curModel = reconstructCodexModel(path, drain.ModelOffset, expectedFileID)
	}
	curForeign := drain.Foreign
	curOwnKey := drain.OwnSessionKey

	wantedOffs := make(map[int64]int, len(prog.EventOffsets))
	for i, off := range prog.EventOffsets {
		wantedOffs[off] = i
	}
	out := make([]codexChunkEvent, len(prog.EventOffsets))
	filled := 0

	curOff := prog.ChunkStartOff
	curPre := drain.SubPrefixSHA
	curTail := drain.SubTailSHA
	for curOff < prog.ChunkEndOff {
		res, err := collector.ProbeJSONLPageBounded(
			context.Background(), path, expectedFileID,
			curOff, prog.ChunkEndOff, curPre, curTail,
			codexDrainPollMaxBytes, codexDrainPollMaxRecords,
			func(rec collector.Record) bool {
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
					}
				}
				if idx, want := wantedOffs[rec.Offset]; want {
					pairKey, roleStr, text, isEv := codexEventMirrorKey(object, closedTurnKey)
					resolved, validRole := roleOf(roleStr)
					if isEv && validRole {
						out[idx] = codexChunkEvent{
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
						}
						filled++
					}
				}
				return true
			},
		)
		if err != nil || res.Rewritten || res.NextOffset <= curOff {
			return nil, true
		}
		curOff = res.NextOffset
		curPre = res.PrefixSHA256
		curTail = res.TailSHA256
		if !res.More {
			break
		}
	}
	if filled != len(prog.EventOffsets) {
		return nil, true
	}
	return out, false
}
