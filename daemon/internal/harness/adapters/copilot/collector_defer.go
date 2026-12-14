package copilot

import (
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

// chunkPayload is the opaque, plaintext-free deferred-segment metadata. The
// native record is re-read at flush time; only its chunk coordinates and an
// opaque message digest are durable.
type chunkPayload struct {
	Index int    `json:"i"`
	Count int    `json:"c"`
	Hash  string `json:"h"`
}

// Finish flushes a partial chunked response at scan end so a killed or still
// running writer never strands already-persisted content in the durable queue.
// When the scan has more bytes the queue stays intact until the final chunk or
// a later poll.
func (s *session) Finish(hasMore bool, _ collector.DecodeRecordContext) (collector.DecodeStep, error) {
	if !hasMore {
		s.pendingChunkMessageHash = ""
	}
	step := collector.DecodeStep{State: s.Continuation()}
	if !hasMore {
		step.Flush = &collector.FlushRequest{All: true}
	}
	return step, nil
}

// Materialize rebuilds one deferred chunk draft from its exact native record.
// Any identity mismatch is terminal, so a rewritten or swapped record can never
// emit text under the wrong chunk coordinates.
func (s *session) Materialize(segment collector.DeferredSegment, line []byte) (collector.Materialized, error) {
	var payload chunkPayload
	if len(segment.Payload) == 0 || json.Unmarshal(segment.Payload, &payload) != nil {
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	object, ok := native.DecodeObject(line)
	if !ok || native.FieldString(object, "type") != "assistant.message" {
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	data := native.Nested(object, "data")
	if data == nil {
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	messageID := native.FieldString(data, "messageId")
	if messageID == "" || native.OpaqueKey("copilot-message", strings.ToLower(messageID)) != payload.Hash {
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	chunkIndex := int(native.FieldInt(data, "chunkIndex"))
	chunkCount := int(native.FieldInt(data, "chunkCount"))
	if data["chunkIndex"] == nil || chunkIndex < 0 || payload.Index < 0 || chunkIndex != payload.Index || chunkCount != payload.Count || chunkCount <= 1 {
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	content := native.FieldString(data, "content")
	if strings.TrimSpace(content) == "" {
		return collector.Materialized{}, collector.ErrDeferredTerminal
	}
	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = s.lastTime
	}
	draft := collector.TurnDraft{
		NativeEntryID:     copilotAssistantEntryID(messageID, chunkIndex, chunkCount),
		ParentEntryID:     native.FieldString(data, "originatingMessageId"),
		Role:              collector.RoleAssistant,
		Model:             native.FirstNonEmpty(native.FieldString(data, "model"), s.model),
		Content:           content,
		StructuredPayload: chunkPayloadMetadata(chunkIndex, chunkCount),
		OccurredAt:        occurredAt,
	}
	return collector.Materialized{
		Draft:        draft,
		Continuation: s.Continuation(),
		Session:      cloneSession(s.session),
	}, nil
}

// Reconcile carries no deferred credits for Copilot: every deferred chunk is a
// distinct native record with no canonical mirror to suppress.
func (s *session) Reconcile(continuation collector.DecoderState, _ []collector.DeferredSegment) (collector.DecoderState, error) {
	return continuation, nil
}

// ApplyDeferredCredits is a no-op for the same reason.
func (s *session) ApplyDeferredCredits([]collector.DeferredSegment) {}
