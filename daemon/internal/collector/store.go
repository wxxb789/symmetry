package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
)

// OutboxAuthRef is the minimal, scrub-safe replay-authorization descriptor
// stored inside a durable OutboxStage. It intentionally excludes raw
// discovered metadata (raw CWD paths, git branch, harness version, title,
// switch markers, unvalidated log IDs) so unscrubbed text can never enter the
// durable outbox. AuthFingerprint is an opaque SHA-256 token binding replay
// to the exact verified enrollment and physical root identity. EnrollmentDigest
// is an opaque SHA-256 token of the enrolled repository's (slug, origin URL,
// optional root identity) so a cold authority can immediately distinguish a
// re-enrolled/re-slugged repository (confirmed revocation) from missing live
// checkout proof (retain stage for rediscovery).
type OutboxAuthRef struct {
	Kind             string  `json:"kind,omitempty"`
	NativeSessionID  string  `json:"native_session_id,omitempty"`
	OwnerSessionID   string  `json:"owner_session_id,omitempty"`
	AuthFingerprint  string  `json:"auth_fingerprint,omitempty"`
	EnrollmentDigest string  `json:"enrollment_digest,omitempty"`
	Binding          Binding `json:"binding"`
}

// unbound reports a stage staged without any replay-authorization descriptor,
// which leaves nothing for the authority to re-verify.
func (r OutboxAuthRef) unbound() bool {
	return r.Binding.Origin == "" && r.AuthFingerprint == ""
}

// BatchWatermark records the exact source-consumption checkpoint committed by
// one encoded batch inside an OutboxStage. When partial batch ACK occurs and
// remaining batches are discarded on revocation/binding-change, the durable
// cursor advances to the last acknowledged batch's watermark so already-ACKed
// source bytes/rows are never re-emitted under a subsequent binding.
type BatchWatermark struct {
	HasOffset         bool                   `json:"ho,omitempty"`
	Offset            int64                  `json:"o,omitempty"`
	PrefixSHA         string                 `json:"p,omitempty"`
	TailSHA           string                 `json:"t,omitempty"`
	RowDigests        map[string]RowDigest   `json:"rd,omitempty"`
	Continuation      json.RawMessage        `json:"c,omitempty"`
	Deferred          []DeferredSegment      `json:"dq,omitempty"`
	HasCont           bool                   `json:"hc,omitempty"`
	Session           *CollectedSession      `json:"s,omitempty"`
	Split             *SplitRecordCheckpoint `json:"sp,omitempty"`
	OversizedIsolated bool                   `json:"oi,omitempty"`
}

// OutboxBlock is the durable terminal block on a pending stage (a permanent
// rejection, an authentication failure, or an unresolved in-flight upload whose
// provenance was revoked). The collector does not busy-retry a blocked stage;
// only an explicit recovery flush retries it.
type OutboxBlock struct {
	Kind      string `json:"kind"`
	Status    int    `json:"status,omitempty"`
	Code      string `json:"code,omitempty"`
	BatchID   string `json:"batch_id,omitempty"`
	Message   string `json:"message,omitempty"`
	BlockedAt string `json:"blocked_at,omitempty"`
}

// OutboxInFlight records a durable pre-send marker for a batch whose HTTP
// Upload was initiated so a process crash or ambiguous transport return before
// ACK settlement never lets recovery discard an unknown remote acceptance.
type OutboxInFlight struct {
	BatchIndex int    `json:"batch_index"`
	BatchID    string `json:"batch_id"`
	StartedAt  string `json:"started_at,omitempty"`
}

// OutboxStage is the durable pre-send state of one source: the proposed cursor
// plus the exact encoded batches. Staging it before the first send makes an
// ACK-loss replay byte-identical even when the native source changed since.
// StageID uniquely identifies the reserved stage; Revision is the cursor
// revision that was reserved at admission. BaseCursor captures the cursor
// committed before the stage was admitted so a partial-ACK revocation can
// carry forward the already-acknowledged prefix cleanly.
type OutboxStage struct {
	SourceID            string            `json:"source_id"`
	StageID             string            `json:"stage_id"`
	Revision            uint64            `json:"revision"`
	Auth                OutboxAuthRef     `json:"auth"`
	BaseCursor          SourceCursor      `json:"base_cursor"`
	Cursor              SourceCursor      `json:"cursor"`
	Batches             []EncodedBatch    `json:"batches"`
	BatchWatermarks     []BatchWatermark  `json:"batch_watermarks,omitempty"`
	Acked               int               `json:"acked"`
	InFlightBatch       *OutboxInFlight   `json:"in_flight_batch,omitempty"`
	OversizedSingleLine bool              `json:"oversized_single_line,omitempty"`
	RetiredContinuation json.RawMessage   `json:"retired_continuation,omitempty"`
	RetiredDeferred     []DeferredSegment `json:"retired_deferred,omitempty"`
	HasRetiredCont      bool              `json:"has_retired_cont,omitempty"`
	Blocked             *OutboxBlock      `json:"blocked,omitempty"`
}

// CursorStore is the single-writer durable cursor and outbox persistence
// interface:
//   - Save is a CAS on expectedRevision and MUST fail with ErrOutboxStagePending
//     if an unsettled stage exists for the source. Quarantine receipts persist
//     in the SAME transaction, so an advanced watermark always implies its
//     evidence survived a crash.
//   - StageOutbox atomically reserves a new stage for (sourceID, expectedRevision)
//     only when no stage is currently pending and the cursor revision matches,
//     persisting quarantine receipts in that same transaction.
//   - MarkOutboxInFlight records the pre-send marker BEFORE Upload is invoked;
//     ClearOutboxInFlight removes it only on a definitive rejection, and
//     AdvanceOutbox removes it together with recording a partial batch ACK.
//   - MarkOutboxBlocked and ClearOutboxBlock set and lift the durable terminal
//     block of a stage.
//   - SettleOutbox atomically commits the staged cursor (CAS on stage.Revision)
//     and removes the outbox entry in a single durable transaction.
//   - DiscardOutbox atomically discards an unsettled stage; when
//     reconcileCursor is non-nil, it commits the reconciled cursor and deletes
//     the stage in one durable transaction so accepted turn coordinates are
//     never forgotten.
//   - DiscardOutboxIfAcked is DiscardOutbox guarded, inside that transaction,
//     by the exact expected Acked count and no in-flight marker, so a stale
//     snapshot can never discard a stage whose acknowledgment has advanced.
//   - ListOutbox returns all pending stages independently of transcript discovery.
//   - ListPendingQuarantineReceipts and MarkQuarantineReceiptDelivered replay
//     exactly the quarantine evidence whose sink call has not completed yet.
//
// Every stage mutation fails with ErrOutboxStageMismatch unless (sourceID,
// stageID) names the pending stage; discarding a source that has no pending
// stage is a no-op.
type CursorStore interface {
	Load(ctx context.Context, sourceID string) (SourceCursor, bool, error)
	Save(ctx context.Context, cursor SourceCursor, expectedRevision uint64, receipts []QuarantineReceipt) error
	LoadOutbox(ctx context.Context, sourceID string) (OutboxStage, bool, error)
	ListOutbox(ctx context.Context) ([]OutboxStage, error)
	StageOutbox(ctx context.Context, stage OutboxStage, expectedRevision uint64, receipts []QuarantineReceipt) error
	MarkOutboxInFlight(ctx context.Context, sourceID, stageID string, marker OutboxInFlight) error
	ClearOutboxInFlight(ctx context.Context, sourceID, stageID string) error
	AdvanceOutbox(ctx context.Context, sourceID, stageID string, acked int) error
	MarkOutboxBlocked(ctx context.Context, sourceID, stageID string, block OutboxBlock) error
	ClearOutboxBlock(ctx context.Context, sourceID, stageID string) error
	SettleOutbox(ctx context.Context, stage OutboxStage) error
	DiscardOutbox(ctx context.Context, sourceID, stageID string, reconcileCursor *SourceCursor) error
	DiscardOutboxIfAcked(ctx context.Context, sourceID, stageID string, expectedAcked int, reconcileCursor *SourceCursor) error
	ListPendingQuarantineReceipts(ctx context.Context) ([]QuarantineReceipt, error)
	MarkQuarantineReceiptDelivered(ctx context.Context, receiptID, deliveredAt string) error
}

// Uploader accepts compressed ingest batches and returns nil only after the
// batch is durably acknowledged.
type Uploader interface {
	Upload(ctx context.Context, batch EncodedBatch) error
}

func computeStageID(sourceID string, revision uint64, batches []EncodedBatch) string {
	h := sha256.New()
	h.Write([]byte(sourceID))
	h.Write([]byte{0})
	h.Write([]byte(fmt.Sprintf("%d", revision)))
	for _, b := range batches {
		h.Write([]byte{0})
		h.Write([]byte(b.BatchID))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cloneCursor(cursor SourceCursor) SourceCursor {
	cursor.RowDigests = maps.Clone(cursor.RowDigests)
	cursor.Deferred = cloneDeferred(cursor.Deferred)
	if cursor.Session != nil {
		copied := *cursor.Session
		cursor.Session = &copied
	}
	if len(cursor.Continuation) > 0 {
		cursor.Continuation = append([]byte(nil), cursor.Continuation...)
	}
	if cursor.SplitCheckpoint != nil {
		copied := *cursor.SplitCheckpoint
		cursor.SplitCheckpoint = &copied
	}
	return cursor
}
