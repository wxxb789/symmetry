package collector

import (
	"fmt"
	"maps"
)

// computeBatchWatermarks derives the exact per-batch committed source offset,
// parser-bound head/tail digests (computed from the SAME verified read
// generation, never reopening the file post-parse), per-batch provider
// continuation snapshot, split-record intra-record ACK checkpoint, and snapshot
// row ledger watermark for each encoded batch.
func computeBatchWatermarks(
	previous SourceCursor,
	next SourceCursor,
	turns []CollectedTurn,
	marks []turnSourceMark,
	batches []EncodedBatch,
	prunedRowKeys []string,
	ref SourceRef,
	scrubber Scrubber,
) ([]BatchWatermark, error) {
	if len(batches) == 0 {
		return nil, nil
	}
	watermarks := make([]BatchWatermark, len(batches))
	isSnapshot := next.RowDigests != nil && (len(next.RowDigests) > 0 || len(previous.RowDigests) > 0)
	var runningRows map[string]RowDigest
	if isSnapshot {
		runningRows = maps.Clone(previous.RowDigests)
		if runningRows == nil {
			runningRows = make(map[string]RowDigest)
		}
		for _, prunedKey := range prunedRowKeys {
			delete(runningRows, prunedKey)
		}
	}
	markBySeq := make(map[int]turnSourceMark, len(turns))
	for i, t := range turns {
		if i < len(marks) {
			markBySeq[t.TurnSeq] = marks[i]
		}
	}
	runningOffset := previous.CommittedOffset
	runningPrefix := previous.PrefixSHA256
	runningTail := previous.TailSHA256
	hasRunningOffset := false
	runningCont := append([]byte(nil), previous.Continuation...)
	hasRunningCont := false
	var runningSession *CollectedSession
	if previous.Session != nil {
		copied := *previous.Session
		runningSession = &copied
	}
	if next.IncarnationSeq > previous.IncarnationSeq {
		runningOffset = 0
		runningPrefix = ""
		runningTail = ""
		runningCont = nil
		runningSession = nil
	}
	for bi, batch := range batches {
		var wm BatchWatermark
		if bi == len(batches)-1 {
			wm.HasOffset = true
			wm.Offset = next.CommittedOffset
			wm.PrefixSHA = next.PrefixSHA256
			wm.TailSHA = next.TailSHA256
			wm.HasCont = true
			if len(next.Continuation) > 0 {
				wm.Continuation = append([]byte(nil), next.Continuation...)
			}
			if next.Session != nil {
				copied := *next.Session
				wm.Session = &copied
			}
			wm.Deferred = cloneDeferred(next.Deferred)
			if isSnapshot {
				wm.RowDigests = maps.Clone(next.RowDigests)
			}
			watermarks[bi] = wm
			continue
		}
		batchMaxOffset := runningOffset
		batchPrefix := runningPrefix
		batchTail := runningTail
		batchHasOffset := hasRunningOffset
		batchCont := runningCont
		batchHasCont := hasRunningCont
		batchSession := runningSession
		var nextBatchStartOffset int64
		var nextBatchStartDeferred bool
		var nextRowKey string
		var nextRowDigest string
		var nextRecordDigest string
		if nextFirst, ok := markBySeq[batches[bi+1].FirstTurnSeq]; ok {
			nextBatchStartOffset = nextFirst.offsetEnd
			nextBatchStartDeferred = nextFirst.deferred
			nextRowKey = nextFirst.rowKey
			nextRowDigest = nextFirst.rowDigest
			nextRecordDigest = nextFirst.recordDigest
		}
		var splitCount int
		splitMatches := func(m turnSourceMark) bool {
			if nextRowKey != "" {
				return m.rowKey == nextRowKey && (nextRowDigest == "" || m.rowDigest == nextRowDigest)
			}
			return nextBatchStartOffset > 0 && !nextBatchStartDeferred && !m.deferred && m.offsetEnd == nextBatchStartOffset &&
				(nextRecordDigest == "" || m.recordDigest == nextRecordDigest)
		}
		priorSplitCount := 0
		for seq := batch.FirstTurnSeq; seq <= batch.LastTurnSeq; seq++ {
			m, ok := markBySeq[seq]
			if !ok {
				continue
			}
			if m.deferred {
				if m.offsetEnd >= batchMaxOffset &&
					(m.offsetEnd == 0 || (m.prefixSHA != "" && m.tailSHA != "")) {
					batchMaxOffset = m.offsetEnd
					batchPrefix = m.prefixSHA
					batchTail = m.tailSHA
					batchHasOffset = true
					if m.continuation != nil {
						batchCont = append([]byte(nil), m.continuation...)
						batchHasCont = true
					}
					if m.session != nil && scrubber != nil {
						var mergeErr error
						batchSession, mergeErr = mergeSession(previous.Session, m.session, ref, scrubber)
						if mergeErr != nil {
							return nil, mergeErr
						}
					}
				}
			} else if m.offsetEnd > batchMaxOffset {
				sharedNativeLine := nextBatchStartOffset > 0 && !nextBatchStartDeferred && m.offsetEnd == nextBatchStartOffset
				if !sharedNativeLine &&
					m.prefixSHA != "" && m.tailSHA != "" {
					batchMaxOffset = m.offsetEnd
					batchPrefix = m.prefixSHA
					batchTail = m.tailSHA
					batchHasOffset = true
					if m.continuation != nil {
						batchCont = append([]byte(nil), m.continuation...)
						batchHasCont = true
					}
					if m.session != nil && scrubber != nil {
						var mergeErr error
						batchSession, mergeErr = mergeSession(previous.Session, m.session, ref, scrubber)
						if mergeErr != nil {
							return nil, mergeErr
						}
					}
				}
			}
			if isSnapshot && m.rowKey != "" && m.rowDigest != "" {
				if nextRowKey == "" || m.rowKey != nextRowKey {
					runningRows[m.rowKey] = RowDigest{Digest: m.rowDigest}
				}
			}
			if splitMatches(m) {
				splitCount++
			}
		}
		if splitCount > 0 {
			splitDigest := nextRecordDigest
			if nextRowKey != "" {
				splitDigest = nextRowDigest
			}
			if previous.SplitCheckpoint != nil && next.IncarnationSeq == previous.IncarnationSeq {
				if (nextRowKey != "" && previous.SplitCheckpoint.RecordRowKey == nextRowKey &&
					previous.SplitCheckpoint.RecordDigest != "" && previous.SplitCheckpoint.RecordDigest == splitDigest) ||
					(nextRowKey == "" && nextBatchStartOffset > 0 && previous.SplitCheckpoint.RecordOffset == nextBatchStartOffset &&
						(previous.SplitCheckpoint.RecordDigest == "" || previous.SplitCheckpoint.RecordDigest == splitDigest)) {
					priorSplitCount = previous.SplitCheckpoint.AckedSubTurns
				}
			}
			for prevBI := range bi {
				for seq := batches[prevBI].FirstTurnSeq; seq <= batches[prevBI].LastTurnSeq; seq++ {
					if pm, ok := markBySeq[seq]; ok && splitMatches(pm) {
						priorSplitCount++
					}
				}
			}
			wm.Split = &SplitRecordCheckpoint{
				RecordOffset:  nextBatchStartOffset,
				RecordRowKey:  nextRowKey,
				RecordDigest:  splitDigest,
				AckedSubTurns: priorSplitCount + splitCount,
			}
		}
		if batchHasOffset {
			runningOffset = batchMaxOffset
			runningPrefix = batchPrefix
			runningTail = batchTail
			hasRunningOffset = true
			wm.HasOffset = true
			wm.Offset = batchMaxOffset
			wm.PrefixSHA = batchPrefix
			wm.TailSHA = batchTail
		}
		if batchHasCont {
			runningCont = batchCont
			hasRunningCont = true
			wm.HasCont = true
			if len(batchCont) > 0 {
				wm.Continuation = append([]byte(nil), batchCont...)
			}
		}
		if lastMark, ok := markBySeq[batch.LastTurnSeq]; ok {
			wm.Deferred = cloneDeferred(lastMark.deferredQueue)
		}
		if batchSession != nil {
			runningSession = batchSession
			copied := *batchSession
			wm.Session = &copied
		}
		if isSnapshot {
			if len(runningRows) > maxSnapshotRowBudget {
				return nil, fmt.Errorf("%w: partial upload watermark exceeds %d rows", ErrSnapshotBudgetExceeded, maxSnapshotRowBudget)
			}
			wm.RowDigests = maps.Clone(runningRows)
		}
		watermarks[bi] = wm
	}
	return watermarks, nil
}
