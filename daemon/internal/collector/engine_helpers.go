package collector

import (
	"maps"
	"time"
)

// oversizedRecordEndOffset returns the exact native-record end offset for an
// OversizedSingleLine delta. When OversizedRecordOffsetEnd is set (always true
// for DeltaFromScan), it is returned verbatim; synthetic test deltas that set
// OversizedSingleLine without OversizedRecordOffsetEnd fall back to NextOffset.
func oversizedRecordEndOffset(delta ParseDelta) int64 {
	if delta.OversizedRecordOffsetEnd > 0 {
		return delta.OversizedRecordOffsetEnd
	}
	return delta.NextOffset
}

func markMatchesOversizedRecord(m turnSourceMark, oversizedEnd int64) bool {
	if m.originOffsetEnd > 0 {
		return oversizedEnd > 0 && m.originOffsetEnd == oversizedEnd
	}
	if m.deferred {
		return false
	}
	if m.offsetEnd == 0 {
		// Synthetic single-record test drafts that omit SourceOffsetEnd still
		// belong to the oversized delta when not marked deferred.
		return true
	}
	return oversizedEnd > 0 && m.offsetEnd == oversizedEnd
}

func isIsolatedOversizedDelta(delta ParseDelta, marks []turnSourceMark) bool {
	if !delta.OversizedSingleLine || len(marks) == 0 {
		return false
	}
	oversizedEnd := oversizedRecordEndOffset(delta)
	for _, m := range marks {
		if !markMatchesOversizedRecord(m, oversizedEnd) {
			return false
		}
	}
	return true
}

func markOversizedBatchProvenance(
	delta ParseDelta,
	turns []CollectedTurn,
	marks []turnSourceMark,
	batches []EncodedBatch,
	watermarks []BatchWatermark,
) {
	if !delta.OversizedSingleLine || len(batches) == 0 || len(watermarks) != len(batches) {
		return
	}
	oversizedEnd := oversizedRecordEndOffset(delta)
	markBySeq := make(map[int]turnSourceMark, len(turns))
	for i, t := range turns {
		if i < len(marks) {
			markBySeq[t.TurnSeq] = marks[i]
		}
	}
	for bi, batch := range batches {
		allOversized := batch.TurnCount > 0
		for seq := batch.FirstTurnSeq; seq <= batch.LastTurnSeq; seq++ {
			m, ok := markBySeq[seq]
			if !ok || !markMatchesOversizedRecord(m, oversizedEnd) {
				allOversized = false
				break
			}
		}
		watermarks[bi].OversizedIsolated = allOversized
	}
}

func canRetireOversizedRejectedBatch(stage OutboxStage, rejectedIdx int) bool {
	if !stage.OversizedSingleLine && (rejectedIdx >= len(stage.BatchWatermarks) || !stage.BatchWatermarks[rejectedIdx].OversizedIsolated) {
		return false
	}
	if len(stage.BatchWatermarks) == len(stage.Batches) {
		for i := rejectedIdx; i < len(stage.Batches); i++ {
			if !stage.BatchWatermarks[i].OversizedIsolated {
				return false
			}
		}
		return true
	}
	return stage.OversizedSingleLine
}

// retiredRejectedCursor constructs the durable cursor after a definitive
// record-specific terminal upload rejection: it advances the file offset,
// digests, continuation, and session state past the rejected record so later
// lines proceed cleanly, while keeping LastTurnSeq at the last actually
// acknowledged turn sequence (not counting the rejected batch's turns).
func retiredRejectedCursor(stage OutboxStage) SourceCursor {
	retired := cloneCursor(stage.Cursor)
	retired.SourceID = stage.SourceID
	if stage.Acked > 0 && stage.Acked <= len(stage.Batches) {
		retired.LastTurnSeq = stage.Batches[stage.Acked-1].LastTurnSeq
		return retired
	}
	if stage.Cursor.IncarnationSeq > stage.BaseCursor.IncarnationSeq {
		retired.LastTurnSeq = 0
	} else {
		retired.LastTurnSeq = stage.BaseCursor.LastTurnSeq
	}
	if stage.HasRetiredCont {
		if len(stage.RetiredContinuation) > 0 {
			retired.Continuation = append([]byte(nil), stage.RetiredContinuation...)
		} else {
			retired.Continuation = nil
		}
		retired.Deferred = cloneDeferred(stage.RetiredDeferred)
	}
	return retired
}

func batchSourceOf(ref SourceRef, session *CollectedSession, incarnationSeq int, scrubber Scrubber) (BatchSource, error) {
	safeNative, err := normalizeNativeID(scrubber, ref.NativeSessionID)
	if err != nil {
		return BatchSource{}, err
	}
	safeOwner, err := normalizeNativeID(scrubber, ref.OwnerSessionID)
	if err != nil {
		return BatchSource{}, err
	}
	source := BatchSource{
		HarnessKind:     ref.Kind,
		NativeSessionID: safeNative,
		OwnerSessionID:  safeOwner,
		Origin:          ref.Binding.Origin,
		RepositorySlug:  ref.Binding.RepositorySlug,
		RunID:           ref.Binding.RunID,
		StartedAt:       normalizeTimestamp(ref.ModifiedAt, time.Unix(0, 0).UTC()),
	}
	if session != nil {
		source.HarnessVersion = session.HarnessVersion
		source.GitBranch = session.GitBranch
		source.HeadOID = session.HeadOID
		source.Title = session.Title
		if session.OwnerSessionID != "" {
			source.OwnerSessionID, err = normalizeNativeID(scrubber, session.OwnerSessionID)
			if err != nil {
				return BatchSource{}, err
			}
		}
		if !session.StartedAt.IsZero() {
			source.StartedAt = normalizeTimestamp(session.StartedAt, source.StartedAt)
		}
	}
	if ref.Seed != nil && ref.Seed.TargetSessionID == ref.NativeSessionID {
		targetInc := ref.Seed.TargetIncarnationSeq
		if targetInc == 0 {
			targetInc = 1
		}
		source.SeedSwitchID = ref.Seed.SwitchID
		source.SeedReceiptSHA256 = ref.Seed.ReceiptSHA256
		source.SeedSourceSessionID, err = normalizeNativeID(scrubber, ref.Seed.SourceSessionID)
		if err != nil {
			return BatchSource{}, err
		}
		source.SeedSourceHarnessKind = ref.Seed.SourceHarnessKind
		source.SeedIncarnationSeq = ref.Seed.SourceIncarnationSeq
		source.SeedTargetIncarnation = targetInc
		if incarnationSeq == targetInc && incarnationSeq == 1 {
			source.SeedUpToTurnSeq = ref.Seed.UpToTurnSeq
			if len(ref.Seed.EntryDigests) > 0 {
				source.SeedEntryDigests = append([]string(nil), ref.Seed.EntryDigests...)
			}
		}
	}
	return source, nil
}

func cursorEquals(a, b SourceCursor) bool {
	return a.SourceID == b.SourceID &&
		a.FileID == b.FileID &&
		a.IncarnationSeq == b.IncarnationSeq &&
		a.CommittedOffset == b.CommittedOffset &&
		a.PrefixSHA256 == b.PrefixSHA256 &&
		a.TailSHA256 == b.TailSHA256 &&
		a.LastTurnSeq == b.LastTurnSeq &&
		string(a.Continuation) == string(b.Continuation) &&
		deferredEquals(a.Deferred, b.Deferred) &&
		splitCheckpointEquals(a.SplitCheckpoint, b.SplitCheckpoint) &&
		sessionEquals(a.Session, b.Session) &&
		maps.EqualFunc(a.RowDigests, b.RowDigests, func(left, right RowDigest) bool { return left == right })
}

func sessionForTurnRange(
	previous *CollectedSession,
	finalSession *CollectedSession,
	marks []turnSourceMark,
	firstIdx, lastIdx, totalTurns int,
	ref SourceRef,
	scrubber Scrubber,
) (*CollectedSession, error) {
	if lastIdx >= totalTurns-1 {
		return finalSession, nil
	}
	for i := lastIdx; i >= firstIdx && i >= 0; i-- {
		if i < len(marks) && marks[i].session != nil {
			return mergeSession(previous, marks[i].session, ref, scrubber)
		}
	}
	return finalSession, nil
}

// mergeSession keeps settled session metadata scrubbed, bounded, and
// replay-stable: StartedAt comes from the native header or first accepted
// baseline and is never overwritten by a later delta or page timestamp.
func mergeSession(previous, delta *CollectedSession, ref SourceRef, scrubber Scrubber) (*CollectedSession, error) {
	version, err := scrubSessionField(scrubber, sanitizeUTF8(ref.HarnessVersion), MaxHarnessVersionBytes)
	if err != nil {
		return nil, err
	}
	branch, err := scrubSessionField(scrubber, sanitizeUTF8(ref.GitBranch), MaxGitBranchBytes)
	if err != nil {
		return nil, err
	}
	safeNative, err := normalizeNativeID(scrubber, ref.NativeSessionID)
	if err != nil {
		return nil, err
	}
	safeOwner, err := normalizeNativeID(scrubber, ref.OwnerSessionID)
	if err != nil {
		return nil, err
	}
	merged := CollectedSession{
		HarnessKind:     ref.Kind,
		HarnessVersion:  version,
		NativeSessionID: safeNative,
		OwnerSessionID:  safeOwner,
		GitBranch:       branch,
	}
	hasBaselineStart := false
	if previous != nil {
		merged = *previous
		if isMarshalableTime(previous.StartedAt) {
			hasBaselineStart = true
		}
	}
	if delta != nil {
		if delta.HarnessKind != "" {
			merged.HarnessKind = delta.HarnessKind
		}
		if delta.HarnessVersion != "" {
			merged.HarnessVersion, err = scrubSessionField(scrubber, sanitizeUTF8(delta.HarnessVersion), MaxHarnessVersionBytes)
			if err != nil {
				return nil, err
			}
		}
		if delta.NativeSessionID != "" {
			merged.NativeSessionID, err = normalizeNativeID(scrubber, delta.NativeSessionID)
			if err != nil {
				return nil, err
			}
		}
		if delta.OwnerSessionID != "" {
			merged.OwnerSessionID, err = normalizeNativeID(scrubber, delta.OwnerSessionID)
			if err != nil {
				return nil, err
			}
		}
		if delta.GitBranch != "" {
			merged.GitBranch, err = scrubSessionField(scrubber, sanitizeUTF8(delta.GitBranch), MaxGitBranchBytes)
			if err != nil {
				return nil, err
			}
		}
		if delta.HeadOID != "" {
			merged.HeadOID = delta.HeadOID
		}
		if delta.Title != "" {
			merged.Title, err = scrubSessionField(scrubber, sanitizeUTF8(delta.Title), MaxTitleBytes)
			if err != nil {
				return nil, err
			}
		}
		if !hasBaselineStart && isMarshalableTime(delta.StartedAt) {
			merged.StartedAt = delta.StartedAt.UTC()
			hasBaselineStart = true
		}
	}
	if !hasBaselineStart {
		merged.StartedAt = normalizeTimestamp(ref.ModifiedAt, time.Unix(0, 0).UTC())
	}
	return &merged, nil
}

func sessionEquals(a, b *CollectedSession) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func splitCheckpointEquals(a, b *SplitRecordCheckpoint) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// reconciledAckedCursor constructs the exact cursor advancement reflecting
// batches already acknowledged by Control before a stage was revoked, including
// the acknowledged turn coordinates and the source-consumption watermark
// (byte offset + digests for JSONL, or committed row ledger for snapshots) so a
// later pass under a different binding resumes strictly after the accepted
// prefix instead of re-emitting already-acknowledged turns.
func reconciledAckedCursor(stage OutboxStage) *SourceCursor {
	if stage.Acked <= 0 || stage.Acked > len(stage.Batches) {
		return nil
	}
	idx := stage.Acked - 1
	lastAcked := stage.Batches[idx]
	reconciled := cloneCursor(stage.BaseCursor)
	reconciled.SourceID = stage.SourceID
	if stage.Cursor.FileID != "" {
		reconciled.FileID = stage.Cursor.FileID
	}
	if lastAcked.IncarnationSeq > reconciled.IncarnationSeq {
		reconciled.IncarnationSeq = lastAcked.IncarnationSeq
		reconciled.LastTurnSeq = lastAcked.LastTurnSeq
		reconciled.CommittedOffset = 0
		reconciled.PrefixSHA256 = ""
		reconciled.TailSHA256 = ""
		reconciled.Continuation = nil
		reconciled.SplitCheckpoint = nil
	} else if lastAcked.IncarnationSeq == reconciled.IncarnationSeq && lastAcked.LastTurnSeq > reconciled.LastTurnSeq {
		reconciled.LastTurnSeq = lastAcked.LastTurnSeq
	}
	if idx < len(stage.BatchWatermarks) {
		wm := stage.BatchWatermarks[idx]
		if wm.HasOffset {
			reconciled.CommittedOffset = wm.Offset
			reconciled.PrefixSHA256 = wm.PrefixSHA
			reconciled.TailSHA256 = wm.TailSHA
		}
		if len(wm.RowDigests) > 0 {
			reconciled.RowDigests = maps.Clone(wm.RowDigests)
		}
		if wm.HasCont {
			if len(wm.Continuation) > 0 {
				reconciled.Continuation = append([]byte(nil), wm.Continuation...)
			} else {
				reconciled.Continuation = nil
			}
		}
		reconciled.Deferred = cloneDeferred(wm.Deferred)
		if wm.Split != nil {
			copied := *wm.Split
			reconciled.SplitCheckpoint = &copied
		} else {
			reconciled.SplitCheckpoint = nil
		}
		if wm.Session != nil {
			copied := *wm.Session
			reconciled.Session = &copied
			return &reconciled
		}
	}
	if stage.Cursor.Session != nil {
		copied := *stage.Cursor.Session
		reconciled.Session = &copied
	}
	return &reconciled
}
