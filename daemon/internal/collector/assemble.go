package collector

import (
	"encoding/json"
	"strings"
	"time"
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
// durable only after every emitted batch is acknowledged.
func BuildTurns(
	ref SourceRef,
	cursor SourceCursor,
	delta ParseDelta,
	scrubber Scrubber,
	now func() time.Time,
) ([]CollectedTurn, IncarnationState) {
	if scrubber == nil {
		scrubber = PassThroughScrubber()
	}
	if now == nil {
		now = time.Now
	}
	fallbackTime := delta.FallbackTime
	if fallbackTime.IsZero() {
		fallbackTime = ref.ModifiedAt
	}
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

	seq := startSeq
	turns := make([]CollectedTurn, 0, len(delta.Turns))
	for _, draft := range delta.Turns {
		if !draft.Role.Valid() {
			continue
		}
		content, payload, files, truncated, omittedBytes := prepareTurn(
			ref, draft, scrubber,
		)
		if strings.TrimSpace(content) == "" && len(payload) == 0 {
			continue
		}
		seq++
		occurredAt := draft.OccurredAt
		if occurredAt.IsZero() {
			occurredAt = fallbackTime
		}
		if occurredAt.IsZero() {
			occurredAt = now()
		}
		imported := draft.IsImportedSeed
		if ref.Seed != nil && seq <= ref.Seed.UpToTurnSeq {
			imported = true
		}
		turns = append(turns, CollectedTurn{
			SessionID:         ref.NativeSessionID,
			IncarnationSeq:    incarnation,
			TurnSeq:           seq,
			NativeEntryID:     draft.NativeEntryID,
			ParentEntryID:     draft.ParentEntryID,
			Role:              draft.Role,
			Model:             draft.Model,
			ToolName:          draft.ToolName,
			FilesTouched:      files,
			FilesTouchedText:  FilesTouchedText(files),
			ContentText:       content,
			ContentSHA256:     hashHex([]byte(content)),
			StructuredPayload: payload,
			IsImportedSeed:    imported,
			OccurredAt:        occurredAt.UTC(),
			ContentTruncated:  truncated,
			OmittedBytes:      omittedBytes,
		})
	}
	state := IncarnationState{
		FileID:          delta.FileID,
		IncarnationSeq:  incarnation,
		CommittedOffset: delta.NextOffset,
		PrefixSHA256:    delta.PrefixSHA256,
		LastTurnSeq:     seq,
	}
	return turns, state
}

func prepareTurn(
	ref SourceRef,
	draft TurnDraft,
	scrubber Scrubber,
) (content string, payload json.RawMessage, files []string, truncated bool, omittedBytes int) {
	omitBody, verifiedFiles := adHocScopeDecision(ref, draft)
	files = verifiedFiles
	content = sanitizeUTF8(draft.Content)
	if omitBody {
		content = OmittedAdHocScope
		payload = retainedOmittedPayload(draft.StructuredPayload, scrubber)
	} else {
		content = scrubber.ScrubText(content)
		payload = scrubPayload(scrubber, draft.StructuredPayload)
	}

	hash := hashHex([]byte(content))
	if len(content) > MaxContentTextBytes {
		truncated = true
		if draft.Role == RoleToolResult || draft.Role == RoleToolCall {
			excerpt, omitted := headTailExcerpt(content, ToolOutputExcerptBytes, ToolOutputExcerptBytes)
			content = truncateUTF8(excerpt, MaxContentTextBytes)
			omittedBytes = omitted
		} else {
			omittedBytes = len(content) - MaxContentTextBytes
			content = truncateUTF8(content, MaxContentTextBytes)
		}
	}
	if len(payload) > MaxStructuredPayloadBytes {
		payload = json.RawMessage(OmittedStructuredPayloadRaw)
	}
	if truncated {
		payload = truncationPayload(payload, omittedBytes, hash)
	}
	return content, payload, files, truncated, omittedBytes
}

func scrubPayload(scrubber Scrubber, payload json.RawMessage) json.RawMessage {
	if len(payload) == 0 {
		return nil
	}
	scrubbed := scrubber.ScrubPayload(payload)
	if len(scrubbed) == 0 || !json.Valid(scrubbed) {
		return nil
	}
	return scrubbed
}

func truncationPayload(payload json.RawMessage, omitted int, sha string) json.RawMessage {
	meta := truncationMetadata{
		Truncated:      true,
		OmittedBytes:   omitted,
		ScrubbedSHA256: sha,
		Payload:        payload,
	}
	encoded, err := json.Marshal(meta)
	if err != nil || len(encoded) > MaxStructuredPayloadBytes {
		meta.Payload = nil
		encoded, err = json.Marshal(meta)
		if err != nil {
			return nil
		}
	}
	return encoded
}
