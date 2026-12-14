package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// ErrQuarantinedRecord reports that one poisoned native draft was skipped and
// its watermark advanced so a single bad record can never deadlock a session.
var ErrQuarantinedRecord = errors.New("collector: record quarantined")

const (
	// QuarantineReasonDeterministicScrubFailure is the closed reason code for a
	// record whose scrubbing fails deterministically (as opposed to a transient
	// scrub-engine failure, which halts the pass without advancing the cursor).
	QuarantineReasonDeterministicScrubFailure = "deterministic_scrub_failure"

	quarantineReasonBytes = 256
	quarantineIDNamespace = "quarantine-receipt\x00"
)

// QuarantineReceipt is the durable, plaintext-free evidence retained for one
// native record that could not be reported because scrubbing rejected it
// deterministically. It names the native source (opaque source id, harness kind,
// scrub-safe native session key) and the exact record coordinates, digests, and
// closed reason code — never transcript content, payload text, filesystem paths,
// or raw native entry ids.
//
// A receipt deliberately carries NO archive session UUID and is never shaped
// into an `archive-quarantine-request`. Control generates that UUID at ingest, so
// the daemon only learns it from an ingest ACK; the record named here failed
// scrubbing and was therefore never ingested, and `/api/v2/archive/quarantine` is
// a user-session-privileged browser operation the daemon cannot call. A
// digest-derived UUID would be an invalid target masquerading as a resolved one,
// whereas this receipt lets the component that does own that privilege map the
// native source to its archive session honestly.
//
// Receipts are persisted by the same SQLite transaction that advances the cursor
// or stages the outbox, delivered to OnQuarantine, and replayed after a restart
// until the sink accepts them.
type QuarantineReceipt struct {
	ReceiptID          string `json:"receipt_id"`
	SourceID           string `json:"source_id"`
	SourceKind         string `json:"source_kind"`
	NativeSessionID    string `json:"native_session_id,omitempty"`
	IncarnationSeq     int    `json:"incarnation_seq,omitempty"`
	TurnSeq            int    `json:"turn_seq"`
	RecordOffsetEnd    int64  `json:"record_offset_end,omitempty"`
	OriginOffsetEnd    int64  `json:"origin_offset_end,omitempty"`
	RecordDigest       string `json:"record_digest,omitempty"`
	ContentDigest      string `json:"content_digest,omitempty"`
	DeferredCheckpoint bool   `json:"deferred_checkpoint,omitempty"`
	Reason             string `json:"reason"`
}

// newQuarantineReceipt builds the receipt for one quarantined draft. nativeID is
// the already scrub-safe native session key; the draft's raw content only ever
// contributes a SHA-256 digest.
func newQuarantineReceipt(ref SourceRef, nativeID string, draft TurnDraft, incarnation, turnSeq int, reason string) QuarantineReceipt {
	receipt := QuarantineReceipt{
		SourceID:           ref.SourceID,
		SourceKind:         ref.Kind,
		NativeSessionID:    nativeID,
		IncarnationSeq:     incarnation,
		TurnSeq:            turnSeq,
		RecordOffsetEnd:    draft.SourceOffsetEnd,
		OriginOffsetEnd:    draft.OriginOffsetEnd,
		RecordDigest:       draft.SourceRecordDigest,
		ContentDigest:      quarantineContentDigest(draft),
		DeferredCheckpoint: draft.DeferredCheckpoint,
		Reason:             quarantineReason(reason),
	}
	receipt.ReceiptID = quarantineReceiptID(receipt)
	return receipt
}

func quarantineReason(reason string) string {
	if len(reason) > quarantineReasonBytes {
		return reason[:quarantineReasonBytes]
	}
	return reason
}

// quarantineContentDigest hashes the rejected draft body so evidence stays
// comparable without disclosing anything the scrubber refused to publish.
func quarantineContentDigest(draft TurnDraft) string {
	if draft.Content == "" && len(draft.StructuredPayload) == 0 {
		return ""
	}
	hash := sha256.New()
	hash.Write([]byte(draft.Content))
	hash.Write([]byte{0})
	hash.Write(draft.StructuredPayload)
	return hex.EncodeToString(hash.Sum(nil))
}

// quarantineReceiptID derives the deterministic idempotency key of one receipt,
// so re-parsing an identical page after a crash can never duplicate evidence and
// a rewind can never re-emit an already delivered receipt.
func quarantineReceiptID(receipt QuarantineReceipt) string {
	hash := sha256.New()
	hash.Write([]byte(quarantineIDNamespace))
	hash.Write([]byte(receipt.SourceID))
	hash.Write([]byte{0})
	hash.Write([]byte(receipt.SourceKind))
	hash.Write([]byte{0})
	hash.Write([]byte(receipt.NativeSessionID))
	hash.Write([]byte{0})
	hash.Write([]byte(fmt.Sprintf("%d\x00%d\x00%d\x00%d", receipt.IncarnationSeq, receipt.TurnSeq, receipt.RecordOffsetEnd, receipt.OriginOffsetEnd)))
	hash.Write([]byte{0})
	hash.Write([]byte(receipt.RecordDigest))
	hash.Write([]byte{0})
	hash.Write([]byte(receipt.ContentDigest))
	hash.Write([]byte{0})
	if receipt.DeferredCheckpoint {
		hash.Write([]byte{1})
	} else {
		hash.Write([]byte{0})
	}
	hash.Write([]byte(receipt.Reason))
	return hex.EncodeToString(hash.Sum(nil))
}

// quarantineError is the typed diagnostic reported through Engine OnError when
// no OnQuarantine sink is configured.
func quarantineError(receipt QuarantineReceipt) error {
	return fmt.Errorf("%w: source %s turn %d: %s", ErrQuarantinedRecord,
		receipt.SourceID, receipt.TurnSeq, receipt.Reason)
}

// deliverQuarantineReceipt hands one receipt to the configured sink.
func (e *Engine) deliverQuarantineReceipt(receipt QuarantineReceipt) error {
	if e.onQuarantine != nil {
		return e.onQuarantine(receipt)
	}
	e.onError(quarantineError(receipt))
	return nil
}

// replayQuarantineReceipts delivers every receipt a page transaction durably
// persisted whose sink call never completed, so a daemon exit between the
// durable write and OnQuarantine cannot lose evidence.
//
// Delivery is serialized by quarantineMu and, inside that lock, always re-read
// from the durable store: DiscoverAndStage and UploadPending run concurrently,
// so an in-memory receipt slice captured before commit could be handed to
// OnQuarantine again after the other pass already marked the same ReceiptID
// delivered. Reading pending rows under the lock makes the store's delivered_at
// marker the single source of truth for at-most-once sink delivery per pending
// row. A receipt is marked delivered only after the sink accepted it; otherwise
// it stays pending and is replayed on the next poll.
func (e *Engine) replayQuarantineReceipts(ctx context.Context) {
	e.quarantineMu.Lock()
	defer e.quarantineMu.Unlock()

	pending, err := e.cursors.ListPendingQuarantineReceipts(ctx)
	if err != nil {
		e.onError(fmt.Errorf("collector: list pending quarantine receipts: %w", err))
		return
	}
	for _, receipt := range pending {
		if err := e.deliverQuarantineReceipt(receipt); err != nil {
			e.onError(fmt.Errorf("collector: quarantine receipt %s undelivered: %w", receipt.ReceiptID, err))
			continue
		}
		deliveredAt := time.Now().UTC().Format(time.RFC3339Nano)
		if err := e.cursors.MarkQuarantineReceiptDelivered(ctx, receipt.ReceiptID, deliveredAt); err != nil {
			e.onError(fmt.Errorf("collector: mark quarantine receipt %s delivered: %w", receipt.ReceiptID, err))
		}
	}
}
