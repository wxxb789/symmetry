package collector

import (
	"encoding/json"
	"errors"
	"strings"
)

type truncationMetadata struct {
	Truncated      bool            `json:"truncated"`
	OmittedBytes   int             `json:"omitted_bytes"`
	ScrubbedSHA256 string          `json:"scrubbed_sha256"`
	Payload        json.RawMessage `json:"payload,omitempty"`
}

// BuildTurns converts provider drafts into immutable turns, enforcing the
// pre-emission scrubber, ad-hoc scope policy, per-field caps, and the
// incarnation-bound turn sequence. It returns the cursor state that becomes
// durable only after every emitted batch is acknowledged. Timestamps never
// fall back to the wall clock: replaying an unchanged source must reproduce
// byte-identical batches. Deterministically unscubbable drafts are skipped and
// the watermark still advances; the engine entry point surfaces the
// corresponding quarantine receipts.
func BuildTurns(
	ref SourceRef,
	cursor SourceCursor,
	delta ParseDelta,
	scrubber Scrubber,
) ([]CollectedTurn, IncarnationState, error) {
	turns, _, state, _, err := buildTurnsWithWatermarks(ref, cursor, delta, scrubber)
	return turns, state, err
}

type turnSourceMark struct {
	offsetEnd       int64
	originOffsetEnd int64
	prefixSHA       string
	tailSHA         string
	recordDigest    string
	continuation    json.RawMessage
	deferredQueue   []DeferredSegment
	session         *CollectedSession
	deferred        bool
	rowKey          string
	rowDigest       string
}

func buildTurnsWithWatermarks(
	ref SourceRef,
	cursor SourceCursor,
	delta ParseDelta,
	scrubber Scrubber,
) ([]CollectedTurn, []turnSourceMark, IncarnationState, []QuarantineReceipt, error) {
	if scrubber == nil {
		return nil, nil, IncarnationState{}, nil, ErrScrubberRequired
	}
	if err := validateSourceIdentityCaps(ref); err != nil {
		return nil, nil, IncarnationState{}, nil, err
	}
	fallbackTime := normalizeTimestamp(delta.FallbackTime, ref.ModifiedAt)
	incarnation := delta.IncarnationSeq
	if incarnation < 1 {
		incarnation = cursor.IncarnationSeq
		if incarnation < 1 {
			incarnation = 1
		}
	}
	startSeq := 0
	if incarnation == cursor.IncarnationSeq {
		startSeq = cursor.LastTurnSeq
	}
	if delta.Rewritten && incarnation <= cursor.IncarnationSeq {
		incarnation = cursor.IncarnationSeq + 1
		startSeq = 0
	}

	// P2-2: If an earlier partial-ACK revocation stopped mid-record on a split
	// >100-turn native record at this exact incarnation, skip the exact number
	// of already-acknowledged sub-turns belonging to that record instead of
	// duplicating them at fresh turn_seq coordinates.
	var activeSplit *SplitRecordCheckpoint
	if !delta.Rewritten && incarnation == cursor.IncarnationSeq && cursor.SplitCheckpoint != nil && cursor.SplitCheckpoint.AckedSubTurns > 0 {
		activeSplit = cursor.SplitCheckpoint
	}
	splitSkipRemaining := 0
	if activeSplit != nil {
		splitSkipRemaining = activeSplit.AckedSubTurns
	}

	seedDigests := seedDigestSet(ref.Seed)
	safeSessionID, err := normalizeNativeID(scrubber, ref.NativeSessionID)
	if err != nil {
		return nil, nil, IncarnationState{}, nil, err
	}
	seq := startSeq
	turns := make([]CollectedTurn, 0, len(delta.Turns))
	marks := make([]turnSourceMark, 0, len(delta.Turns))
	quarantined := make([]QuarantineReceipt, 0)
	for draftIndex, draft := range delta.Turns {
		if !draft.Role.Valid() {
			continue
		}
		prepared, scrubErr := prepareTurn(ref, draft, scrubber)
		if scrubErr != nil {
			if errors.Is(scrubErr, ErrScrubTransient) {
				return nil, nil, IncarnationState{}, nil, scrubErr
			}
			quarantined = append(quarantined, newQuarantineReceipt(ref, safeSessionID, draft, incarnation, seq+1, QuarantineReasonDeterministicScrubFailure))
			continue
		}
		if strings.TrimSpace(prepared.content) == "" && len(prepared.payload) == 0 {
			continue
		}
		if splitSkipRemaining > 0 && draftMatchesSplitCheckpoint(draft, activeSplit) {
			splitSkipRemaining--
			continue
		}
		meta, quarantinedDraft, metaErr := scrubDraftMeta(scrubber, draft)
		if metaErr != nil {
			return nil, nil, IncarnationState{}, nil, metaErr
		}
		if quarantinedDraft {
			quarantined = append(quarantined, newQuarantineReceipt(ref, safeSessionID, draft, incarnation, seq+1, QuarantineReasonDeterministicScrubFailure))
			continue
		}
		seq++
		occurredAt := normalizeTimestamp(draft.OccurredAt, fallbackTime)
		fullDigest := prepared.scrubbedFullSHA
		if fullDigest == "" {
			fullDigest = prepared.sha
		}
		turns = append(turns, CollectedTurn{
			SessionID:         safeSessionID,
			IncarnationSeq:    incarnation,
			TurnSeq:           seq,
			NativeEntryID:     meta.entryID,
			ParentEntryID:     meta.parentID,
			Role:              draft.Role,
			Model:             meta.model,
			ToolName:          meta.toolName,
			FilesTouched:      prepared.files,
			FilesTouchedText:  FilesTouchedText(prepared.files),
			ContentText:       prepared.content,
			ContentSHA256:     prepared.sha,
			StructuredPayload: prepared.payload,
			IsImportedSeed:    importedSeed(ref, draft, incarnation, seq, fullDigest, prepared.scopeOmitted, seedDigests),
			OccurredAt:        occurredAt,
			ContentTruncated:  prepared.truncated,
			OmittedBytes:      prepared.omittedBytes,
		})
		var deferredQueue []DeferredSegment
		if draftIndex < len(delta.TurnDeferred) {
			deferredQueue = cloneDeferred(delta.TurnDeferred[draftIndex])
		}
		marks = append(marks, turnSourceMark{
			offsetEnd:       draft.SourceOffsetEnd,
			originOffsetEnd: draft.OriginOffsetEnd,
			prefixSHA:       draft.SourcePrefixSHA256,
			tailSHA:         draft.SourceTailSHA256,
			recordDigest:    draft.SourceRecordDigest,
			continuation:    draft.RecordContinuation,
			deferredQueue:   deferredQueue,
			session:         draft.RecordSession,
			deferred:        draft.DeferredCheckpoint,
			rowKey:          draft.SnapshotRowKey,
			rowDigest:       draft.SnapshotRowDigest,
		})
	}
	state := IncarnationState{
		FileID:          delta.FileID,
		IncarnationSeq:  incarnation,
		CommittedOffset: delta.NextOffset,
		PrefixSHA256:    delta.PrefixSHA256,
		TailSHA256:      delta.TailSHA256,
		LastTurnSeq:     seq,
		Continuation:    delta.Continuation,
		Deferred:        cloneDeferred(delta.Deferred),
		SplitCheckpoint: nil,
	}
	return turns, marks, state, quarantined, nil
}

type scrubbedDraftMeta struct {
	entryID  string
	parentID string
	model    string
	toolName string
}

// scrubDraftMeta scrubs every scalar metadata field of a draft. A transient
// error propagates so the pass halts; any deterministic failure quarantines
// the whole draft so no partially scrubbed turn is emitted.
func scrubDraftMeta(scrubber Scrubber, draft TurnDraft) (scrubbedDraftMeta, bool, error) {
	var out scrubbedDraftMeta
	fields := []struct {
		raw string
		max int
		dst *string
	}{
		{draft.NativeEntryID, MaxEntryIDBytes, &out.entryID},
		{draft.ParentEntryID, MaxEntryIDBytes, &out.parentID},
		{draft.Model, MaxModelBytes, &out.model},
		{draft.ToolName, MaxToolNameBytes, &out.toolName},
	}
	for _, field := range fields {
		scrubbed, err := scrubMetadata(scrubber, field.raw, field.max)
		if err != nil {
			if errors.Is(err, ErrScrubTransient) {
				return scrubbedDraftMeta{}, false, err
			}
			return scrubbedDraftMeta{}, true, nil
		}
		*field.dst = scrubbed
	}
	return out, false, nil
}

func draftMatchesSplitCheckpoint(draft TurnDraft, cp *SplitRecordCheckpoint) bool {
	if cp == nil || cp.AckedSubTurns <= 0 {
		return false
	}
	if cp.RecordRowKey != "" {
		if draft.SnapshotRowKey != cp.RecordRowKey {
			return false
		}
		if cp.RecordDigest == "" || draft.SnapshotRowDigest == "" {
			return false
		}
		return draft.SnapshotRowDigest == cp.RecordDigest
	}
	if cp.RecordOffset > 0 {
		if draft.DeferredCheckpoint || draft.SourceOffsetEnd != cp.RecordOffset {
			return false
		}
		if cp.RecordDigest != "" {
			return draft.SourceRecordDigest == cp.RecordDigest
		}
		return true
	}
	return false
}

func validateSourceIdentityCaps(ref SourceRef) error {
	if len(ref.Kind) > MaxHarnessKindBytes ||
		len(ref.NativeSessionID) > MaxNativeSessionIDBytes ||
		len(ref.OwnerSessionID) > MaxNativeSessionIDBytes ||
		len(ref.Binding.RepositorySlug) > MaxRepositorySlugBytes ||
		len(ref.Binding.RunID) > MaxRunIDBytes {
		return ErrSourceIdentityTooLarge
	}
	if ref.Seed != nil && (len(ref.Seed.SwitchID) > MaxSwitchIDBytes ||
		len(ref.Seed.SourceSessionID) > MaxNativeSessionIDBytes ||
		len(ref.Seed.TargetSessionID) > MaxNativeSessionIDBytes ||
		len(ref.Seed.EntryDigests) > MaxSeedEntryDigests) {
		return ErrSourceIdentityTooLarge
	}
	if ref.Seed != nil && ref.Seed.ReceiptSHA256 != "" && !isHexSHA256(ref.Seed.ReceiptSHA256) {
		return ErrInvalidReceipt
	}
	return nil
}

func seedDigestSet(seed *SeedLineage) map[string]struct{} {
	if seed == nil || len(seed.EntryDigests) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(seed.EntryDigests))
	for _, digest := range seed.EntryDigests {
		set[digest] = struct{}{}
	}
	return set
}

func importedSeed(
	ref SourceRef,
	draft TurnDraft,
	incarnation, seq int,
	fullScrubbedSHA string,
	scopeOmitted bool,
	digests map[string]struct{},
) bool {
	seed := ref.Seed
	if seed == nil || seed.TargetSessionID != ref.NativeSessionID {
		return false
	}
	targetInc := seed.TargetIncarnationSeq
	if targetInc == 0 {
		targetInc = 1
	}
	if incarnation != targetInc || incarnation != 1 {
		return false
	}
	// Scope-omitted ad-hoc tool bodies carry the shared sentinel
	// [OMITTED:UNVERIFIED_AD_HOC_TOOL_SCOPE], not full scrubbed body evidence.
	// Exclude them from entry-digest matching so a receipt matching the sentinel
	// can never mark a changed omitted body imported; only an authenticated
	// UpToTurnSeq boundary may match a scope-omitted entry.
	if !scopeOmitted && len(digests) > 0 && draft.NativeEntryID != "" && fullScrubbedSHA != "" {
		if _, ok := digests[SeedEntryDigest(draft.Role, draft.NativeEntryID, fullScrubbedSHA)]; ok {
			return true
		}
	}
	return seed.UpToTurnSeq > 0 && seq <= seed.UpToTurnSeq
}

func scrubMetadata(scrubber Scrubber, value string, max int) (string, error) {
	if value == "" {
		return "", nil
	}
	scrubbed, err := scrubber.ScrubText(value)
	if err != nil {
		return "", scrubFailure("record metadata", err)
	}
	return truncateUTF8(scrubbed, max), nil
}

func scrubPaths(scrubber Scrubber, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	scrubbed := make([]string, 0, len(files))
	for _, file := range files {
		value, err := scrubMetadata(scrubber, file, MaxPathBytes)
		if err != nil {
			return nil, err
		}
		scrubbed = append(scrubbed, value)
	}
	return NormalizeFilesTouched(scrubbed), nil
}

type preparedTurn struct {
	content         string
	payload         json.RawMessage
	files           []string
	sha             string
	scrubbedFullSHA string
	scopeOmitted    bool
	truncated       bool
	omittedBytes    int
}

func prepareTurn(
	ref SourceRef,
	draft TurnDraft,
	scrubber Scrubber,
) (preparedTurn, error) {
	omitBody, verifiedFiles := adHocScopeDecision(ref, draft)
	files, err := scrubPaths(scrubber, verifiedFiles)
	if err != nil {
		return preparedTurn{}, err
	}
	scrubbedPayload, err := scrubStructured(scrubber, draft.StructuredPayload)
	if err != nil {
		return preparedTurn{}, err
	}
	var content string
	var payload json.RawMessage
	if omitBody {
		content = OmittedAdHocScope
		payload = retainedOmittedPayload(scrubbedPayload)
	} else {
		payload = scrubbedPayload
		rawContent := sanitizeUTF8(draft.Content)
		if rawContent != "" {
			scrubbed, serr := scrubber.ScrubText(rawContent)
			if serr != nil {
				return preparedTurn{}, scrubFailure("record content", serr)
			}
			content = scrubbed
		} else if len(payload) > 0 {
			content = string(payload)
		}
	}

	fullScrubbed := content
	var truncated bool
	var omittedBytes int
	content, truncated, omittedBytes = capContent(content, draft.Role)
	sha := hashHex([]byte(content))
	if encodedPayloadBytes(payload) > MaxStructuredPayloadBytes {
		payload = json.RawMessage(OmittedStructuredPayloadRaw)
		truncated = true
	}
	scrubbedFullSHA := ""
	if truncated {
		scrubbedFullSHA = hashHex([]byte(fullScrubbed))
		payload = truncationPayload(payload, omittedBytes, scrubbedFullSHA)
	}
	return preparedTurn{
		content:         content,
		payload:         payload,
		files:           files,
		sha:             sha,
		scrubbedFullSHA: scrubbedFullSHA,
		scopeOmitted:    omitBody,
		truncated:       truncated,
		omittedBytes:    omittedBytes,
	}, nil
}

// capContent applies the 32 KiB content ceiling. Tool bodies keep a bounded
// head/tail excerpt whose marker is inside the 4 KiB excerpt budget; omissions
// are counted from the bytes actually dropped after rune-boundary rollback.
func capContent(content string, role Role) (string, bool, int) {
	if len(content) <= MaxContentTextBytes {
		return content, false, 0
	}
	if role == RoleToolResult || role == RoleToolCall {
		excerpt, omitted := headTailExcerpt(content, ToolOutputExcerptBytes)
		return excerpt, true, omitted
	}
	clamped := truncateUTF8(content, MaxContentTextBytes)
	return clamped, true, len(content) - len(clamped)
}

func scrubStructured(scrubber Scrubber, payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	compacted, ok := compactJSON(payload)
	if !ok {
		return nil, nil
	}
	scrubbed, err := scrubber.ScrubPayload(json.RawMessage(compacted))
	if err != nil {
		return nil, scrubFailure("record payload", err)
	}
	compacted, ok = compactJSON(scrubbed)
	if !ok {
		return nil, nil
	}
	return compacted, nil
}

func truncationPayload(payload json.RawMessage, omitted int, sha string) json.RawMessage {
	if len(payload) > 0 && encodedPayloadBytes(payload) < 0 {
		payload = nil
	}
	meta := truncationMetadata{
		Truncated:      true,
		OmittedBytes:   omitted,
		ScrubbedSHA256: sha,
		Payload:        payload,
	}
	encoded, err := json.Marshal(meta)
	if err != nil || encodedPayloadBytes(encoded) > MaxStructuredPayloadBytes {
		meta.Payload = nil
		encoded, err = json.Marshal(meta)
		if err != nil {
			return nil
		}
	}
	return encoded
}
