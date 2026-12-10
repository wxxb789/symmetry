package collector

import (
	"encoding/json"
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
// byte-identical batches.
func BuildTurns(
	ref SourceRef,
	cursor SourceCursor,
	delta ParseDelta,
	scrubber Scrubber,
) ([]CollectedTurn, IncarnationState, error) {
	turns, _, state, err := buildTurnsWithWatermarks(ref, cursor, delta, scrubber)
	return turns, state, err
}

type turnSourceMark struct {
	offsetEnd       int64
	originOffsetEnd int64
	prefixSHA       string
	tailSHA         string
	recordDigest    string
	continuation    json.RawMessage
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
) ([]CollectedTurn, []turnSourceMark, IncarnationState, error) {
	if scrubber == nil {
		return nil, nil, IncarnationState{}, ErrScrubberRequired
	}
	if err := validateSourceIdentityCaps(ref); err != nil {
		return nil, nil, IncarnationState{}, err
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
	safeSessionID := normalizeNativeID(scrubber, ref.NativeSessionID)
	seq := startSeq
	turns := make([]CollectedTurn, 0, len(delta.Turns))
	marks := make([]turnSourceMark, 0, len(delta.Turns))
	for _, draft := range delta.Turns {
		if !draft.Role.Valid() {
			continue
		}
		content, payload, files, sha, scrubbedFullSHA, scopeOmitted, truncated, omittedBytes := prepareTurn(ref, draft, scrubber)
		if strings.TrimSpace(content) == "" && len(payload) == 0 {
			continue
		}
		if splitSkipRemaining > 0 && draftMatchesSplitCheckpoint(draft, activeSplit) {
			splitSkipRemaining--
			continue
		}
		seq++
		occurredAt := normalizeTimestamp(draft.OccurredAt, fallbackTime)
		scrubbedFiles := scrubPaths(scrubber, files)
		fullDigest := scrubbedFullSHA
		if fullDigest == "" {
			fullDigest = sha
		}
		turns = append(turns, CollectedTurn{
			SessionID:         safeSessionID,
			IncarnationSeq:    incarnation,
			TurnSeq:           seq,
			NativeEntryID:     scrubMetadata(scrubber, draft.NativeEntryID, MaxEntryIDBytes),
			ParentEntryID:     scrubMetadata(scrubber, draft.ParentEntryID, MaxEntryIDBytes),
			Role:              draft.Role,
			Model:             scrubMetadata(scrubber, draft.Model, MaxModelBytes),
			ToolName:          scrubMetadata(scrubber, draft.ToolName, MaxToolNameBytes),
			FilesTouched:      scrubbedFiles,
			FilesTouchedText:  FilesTouchedText(scrubbedFiles),
			ContentText:       content,
			ContentSHA256:     sha,
			StructuredPayload: payload,
			IsImportedSeed:    importedSeed(ref, draft, incarnation, seq, fullDigest, scopeOmitted, seedDigests),
			OccurredAt:        occurredAt,
			ContentTruncated:  truncated,
			OmittedBytes:      omittedBytes,
		})
		marks = append(marks, turnSourceMark{
			offsetEnd:       draft.SourceOffsetEnd,
			originOffsetEnd: draft.OriginOffsetEnd,
			prefixSHA:       draft.SourcePrefixSHA256,
			tailSHA:         draft.SourceTailSHA256,
			recordDigest:    draft.SourceRecordDigest,
			continuation:    draft.RecordContinuation,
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
		SplitCheckpoint: nil,
	}
	return turns, marks, state, nil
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

func scrubMetadata(scrubber Scrubber, value string, max int) string {
	if value == "" {
		return ""
	}
	return truncateUTF8(scrubber.ScrubText(value), max)
}

func scrubPaths(scrubber Scrubber, files []string) []string {
	if len(files) == 0 {
		return nil
	}
	scrubbed := make([]string, 0, len(files))
	for _, file := range files {
		scrubbed = append(scrubbed, scrubMetadata(scrubber, file, MaxPathBytes))
	}
	return NormalizeFilesTouched(scrubbed)
}

func prepareTurn(
	ref SourceRef,
	draft TurnDraft,
	scrubber Scrubber,
) (content string, payload json.RawMessage, files []string, sha string, scrubbedFullSHA string, scopeOmitted bool, truncated bool, omittedBytes int) {
	omitBody, verifiedFiles := adHocScopeDecision(ref, draft)
	scopeOmitted = omitBody
	files = verifiedFiles
	scrubbedPayload := scrubStructured(scrubber, draft.StructuredPayload)
	if omitBody {
		content = OmittedAdHocScope
		payload = retainedOmittedPayload(scrubbedPayload)
	} else {
		payload = scrubbedPayload
		rawContent := sanitizeUTF8(draft.Content)
		if rawContent != "" {
			content = scrubber.ScrubText(rawContent)
		} else if len(payload) > 0 {
			content = string(payload)
		}
	}

	fullScrubbed := content
	content, truncated, omittedBytes = capContent(content, draft.Role)
	sha = hashHex([]byte(content))
	if encodedPayloadBytes(payload) > MaxStructuredPayloadBytes {
		payload = json.RawMessage(OmittedStructuredPayloadRaw)
		truncated = true
	}
	if truncated {
		scrubbedFullSHA = hashHex([]byte(fullScrubbed))
		payload = truncationPayload(payload, omittedBytes, scrubbedFullSHA)
	}
	return content, payload, files, sha, scrubbedFullSHA, scopeOmitted, truncated, omittedBytes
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

func scrubStructured(scrubber Scrubber, payload json.RawMessage) json.RawMessage {
	if len(payload) == 0 {
		return nil
	}
	compacted, ok := compactJSON(payload)
	if !ok {
		return nil
	}
	scrubbed := scrubber.ScrubPayload(json.RawMessage(compacted))
	compacted, ok = compactJSON(scrubbed)
	if !ok {
		return nil
	}
	return compacted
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
