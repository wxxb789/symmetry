package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"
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

// OutboxStage is the durable pre-send state of one source: the proposed cursor
// plus the exact encoded batches. Staging it before the first send makes an
// ACK-loss replay byte-identical even when the native source changed since.
// StageID uniquely identifies the reserved stage; Revision is the cursor
// revision that was reserved at admission. BaseCursor captures the cursor
// committed before the stage was admitted so a partial-ACK revocation can
// carry forward the already-acknowledged prefix cleanly.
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

// OutboxBlockStore optionally persists terminal non-retryable block state on a
// pending OutboxStage so the collector stops busy-retrying permanent 4xx /
// auth failures on every 30s tick until recovery or re-authentication clears it.
type OutboxBlockStore interface {
	MarkOutboxBlocked(ctx context.Context, sourceID, stageID string, block OutboxBlock) error
	ClearOutboxBlock(ctx context.Context, sourceID, stageID string) error
}

// OutboxAckCASStore optionally guards stage discard with an exact expected
// Acked count inside the durable transaction so a stale snapshot can never
// discard a stage whose acknowledgment watermark has already advanced.
type OutboxAckCASStore interface {
	DiscardOutboxIfAcked(ctx context.Context, sourceID, stageID string, expectedAcked int, reconcileCursor *SourceCursor) error
}

// OutboxInFlightStore optionally persists per-stage in-flight send markers
// BEFORE invoking Upload and clears them only on definitive ACK or rejection.
type OutboxInFlightStore interface {
	MarkOutboxInFlight(ctx context.Context, sourceID, stageID string, marker OutboxInFlight) error
	ClearOutboxInFlight(ctx context.Context, sourceID, stageID string) error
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
//   - AdvanceOutbox records partial batch ACK progress keyed to StageID.
//   - SettleOutbox atomically commits the staged cursor (CAS on stage.Revision)
//     and removes the outbox entry in a single durable transaction.
//   - DiscardOutbox atomically discards an unsettled stage; when
//     reconcileCursor is non-nil (for a revoked stage with already-acknowledged
//     batches), it commits the reconciled cursor and deletes the stage in one
//     durable transaction so accepted turn coordinates are never forgotten.
//   - ListOutbox returns all pending stages independently of transcript discovery.
//   - ListPendingQuarantineReceipts and MarkQuarantineReceiptDelivered replay
//     exactly the quarantine evidence whose sink call has not completed yet.
type CursorStore interface {
	Load(ctx context.Context, sourceID string) (SourceCursor, bool, error)
	Save(ctx context.Context, cursor SourceCursor, expectedRevision uint64, receipts []QuarantineReceipt) error
	LoadOutbox(ctx context.Context, sourceID string) (OutboxStage, bool, error)
	ListOutbox(ctx context.Context) ([]OutboxStage, error)
	StageOutbox(ctx context.Context, stage OutboxStage, expectedRevision uint64, receipts []QuarantineReceipt) error
	AdvanceOutbox(ctx context.Context, sourceID, stageID string, acked int) error
	SettleOutbox(ctx context.Context, stage OutboxStage) error
	DiscardOutbox(ctx context.Context, sourceID, stageID string, reconcileCursor *SourceCursor) error
	ListPendingQuarantineReceipts(ctx context.Context) ([]QuarantineReceipt, error)
	MarkQuarantineReceiptDelivered(ctx context.Context, receiptID, deliveredAt string) error
}

// Uploader accepts compressed ingest batches and returns nil only after the
// batch is durably acknowledged.
type Uploader interface {
	Upload(ctx context.Context, batch EncodedBatch) error
}

type MemoryCursorStore struct {
	mu          sync.Mutex
	cursors     map[string]SourceCursor
	outbox      map[string]OutboxStage
	quarantines map[string]memoryQuarantineReceipt
}

// memoryQuarantineReceipt mirrors one durable quarantine row: the plaintext-free
// receipt document plus its delivery status.
type memoryQuarantineReceipt struct {
	receipt     QuarantineReceipt
	createdAt   string
	deliveredAt string
}

func NewMemoryCursorStore() *MemoryCursorStore {
	return &MemoryCursorStore{
		cursors:     make(map[string]SourceCursor),
		outbox:      make(map[string]OutboxStage),
		quarantines: make(map[string]memoryQuarantineReceipt),
	}
}

func (s *MemoryCursorStore) Load(_ context.Context, sourceID string) (SourceCursor, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor, ok := s.cursors[sourceID]
	if !ok {
		return SourceCursor{}, false, nil
	}
	return cloneCursor(cursor), true, nil
}

func (s *MemoryCursorStore) Save(_ context.Context, cursor SourceCursor, expectedRevision uint64, receipts []QuarantineReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, pending := s.outbox[cursor.SourceID]; pending {
		return ErrOutboxStagePending
	}
	if !s.revisionMatchesLocked(cursor.SourceID, expectedRevision) {
		return ErrCursorConflict
	}
	cursor.Revision = expectedRevision + 1
	s.cursors[cursor.SourceID] = cloneCursor(cursor)
	s.putQuarantineReceiptsLocked(cursor.SourceID, receipts)
	return nil
}

func (s *MemoryCursorStore) LoadOutbox(_ context.Context, sourceID string) (OutboxStage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.outbox[sourceID]
	if !ok {
		return OutboxStage{}, false, nil
	}
	return cloneOutboxStage(stage), true, nil
}

func (s *MemoryCursorStore) ListOutbox(_ context.Context) ([]OutboxStage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stages := make([]OutboxStage, 0, len(s.outbox))
	for _, stage := range s.outbox {
		stages = append(stages, cloneOutboxStage(stage))
	}
	sort.Slice(stages, func(i, j int) bool { return stages[i].SourceID < stages[j].SourceID })
	return stages, nil
}

func (s *MemoryCursorStore) StageOutbox(_ context.Context, stage OutboxStage, expectedRevision uint64, receipts []QuarantineReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stage.SourceID == "" || stage.StageID == "" {
		return fmt.Errorf("%w: missing source or stage id", ErrInvalidBatch)
	}
	if _, pending := s.outbox[stage.SourceID]; pending {
		return ErrOutboxStagePending
	}
	if !s.revisionMatchesLocked(stage.SourceID, expectedRevision) {
		return ErrCursorConflict
	}
	stage.Revision = expectedRevision
	s.outbox[stage.SourceID] = cloneOutboxStage(stage)
	s.putQuarantineReceiptsLocked(stage.SourceID, receipts)
	return nil
}

// putQuarantineReceiptsLocked persists the receipts of one committed page and
// prunes already delivered rows of the same source, mirroring the SQLite
// transaction exactly.
func (s *MemoryCursorStore) putQuarantineReceiptsLocked(sourceID string, receipts []QuarantineReceipt) {
	if len(receipts) > 0 {
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		for _, receipt := range receipts {
			if _, exists := s.quarantines[receipt.ReceiptID]; exists {
				continue
			}
			s.quarantines[receipt.ReceiptID] = memoryQuarantineReceipt{
				receipt:   receipt,
				createdAt: createdAt,
			}
		}
	}
	for id, stored := range s.quarantines {
		if stored.receipt.SourceID == sourceID && stored.deliveredAt != "" {
			delete(s.quarantines, id)
		}
	}
}

func (s *MemoryCursorStore) ListPendingQuarantineReceipts(context.Context) ([]QuarantineReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type pending struct {
		receipt   QuarantineReceipt
		createdAt string
	}
	entries := make([]pending, 0, len(s.quarantines))
	for _, stored := range s.quarantines {
		if stored.deliveredAt != "" {
			continue
		}
		entries = append(entries, pending{receipt: stored.receipt, createdAt: stored.createdAt})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].createdAt != entries[j].createdAt {
			return entries[i].createdAt < entries[j].createdAt
		}
		return entries[i].receipt.ReceiptID < entries[j].receipt.ReceiptID
	})
	receipts := make([]QuarantineReceipt, len(entries))
	for i, entry := range entries {
		receipts[i] = entry.receipt
	}
	return receipts, nil
}

func (s *MemoryCursorStore) MarkQuarantineReceiptDelivered(_ context.Context, receiptID, deliveredAt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.quarantines[receiptID]
	if !ok || stored.deliveredAt != "" {
		return nil
	}
	stored.deliveredAt = deliveredAt
	s.quarantines[receiptID] = stored
	return nil
}

func (s *MemoryCursorStore) AdvanceOutbox(_ context.Context, sourceID, stageID string, acked int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.outbox[sourceID]
	if !ok || stage.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	if acked > stage.Acked || stage.InFlightBatch != nil {
		if acked > stage.Acked {
			stage.Acked = acked
		}
		stage.InFlightBatch = nil
		s.outbox[sourceID] = stage
	}
	return nil
}

func (s *MemoryCursorStore) MarkOutboxInFlight(_ context.Context, sourceID, stageID string, marker OutboxInFlight) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.outbox[sourceID]
	if !ok || stage.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	copied := marker
	stage.InFlightBatch = &copied
	s.outbox[sourceID] = stage
	return nil
}

func (s *MemoryCursorStore) ClearOutboxInFlight(_ context.Context, sourceID, stageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.outbox[sourceID]
	if !ok || stage.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	if stage.InFlightBatch != nil {
		stage.InFlightBatch = nil
		s.outbox[sourceID] = stage
	}
	return nil
}

func (s *MemoryCursorStore) SettleOutbox(_ context.Context, stage OutboxStage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.outbox[stage.SourceID]
	if !ok || existing.StageID != stage.StageID {
		return ErrOutboxStageMismatch
	}
	if !s.revisionMatchesLocked(stage.SourceID, existing.Revision) {
		return ErrCursorConflict
	}
	committed := cloneCursor(existing.Cursor)
	committed.Revision = existing.Revision + 1
	s.cursors[stage.SourceID] = committed
	delete(s.outbox, stage.SourceID)
	return nil
}

func (s *MemoryCursorStore) DiscardOutbox(_ context.Context, sourceID, stageID string, reconcileCursor *SourceCursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.outbox[sourceID]
	if !ok {
		return nil
	}
	if stageID != "" && existing.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	if reconcileCursor != nil {
		if !s.revisionMatchesLocked(sourceID, existing.Revision) {
			return ErrCursorConflict
		}
		committed := cloneCursor(*reconcileCursor)
		committed.SourceID = sourceID
		committed.Revision = existing.Revision + 1
		s.cursors[sourceID] = committed
	}
	delete(s.outbox, sourceID)
	return nil
}

func (s *MemoryCursorStore) DiscardOutboxIfAcked(_ context.Context, sourceID, stageID string, expectedAcked int, reconcileCursor *SourceCursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.outbox[sourceID]
	if !ok {
		return nil
	}
	if stageID != "" && existing.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	if existing.Acked != expectedAcked {
		return ErrOutboxStageMismatch
	}
	if existing.InFlightBatch != nil {
		return ErrOutboxStageMismatch
	}
	if reconcileCursor != nil {
		if !s.revisionMatchesLocked(sourceID, existing.Revision) {
			return ErrCursorConflict
		}
		committed := cloneCursor(*reconcileCursor)
		committed.SourceID = sourceID
		committed.Revision = existing.Revision + 1
		s.cursors[sourceID] = committed
	}
	delete(s.outbox, sourceID)
	return nil
}

func (s *MemoryCursorStore) MarkOutboxBlocked(_ context.Context, sourceID, stageID string, block OutboxBlock) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.outbox[sourceID]
	if !ok || stage.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	copied := block
	stage.Blocked = &copied
	s.outbox[sourceID] = stage
	return nil
}

func (s *MemoryCursorStore) ClearOutboxBlock(_ context.Context, sourceID, stageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sourceID == "" {
		if stageID != "" {
			return ErrOutboxStageMismatch
		}
		for id, stage := range s.outbox {
			if stage.Blocked != nil {
				stage.Blocked = nil
				s.outbox[id] = stage
			}
		}
		return nil
	}
	stage, ok := s.outbox[sourceID]
	if !ok {
		return ErrOutboxStageMismatch
	}
	if stageID != "" && stage.StageID != stageID {
		return ErrOutboxStageMismatch
	}
	stage.Blocked = nil
	s.outbox[sourceID] = stage
	return nil
}

func (s *MemoryCursorStore) revisionMatchesLocked(sourceID string, expectedRevision uint64) bool {
	current, ok := s.cursors[sourceID]
	if expectedRevision == 0 {
		return !ok || current.Revision == 0
	}
	return ok && current.Revision == expectedRevision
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

func cloneOutboxStage(stage OutboxStage) OutboxStage {
	batches := make([]EncodedBatch, len(stage.Batches))
	for i, b := range stage.Batches {
		b.Payload = append([]byte(nil), b.Payload...)
		batches[i] = b
	}
	stage.Batches = batches
	if len(stage.BatchWatermarks) > 0 {
		watermarks := make([]BatchWatermark, len(stage.BatchWatermarks))
		for i, w := range stage.BatchWatermarks {
			w.RowDigests = maps.Clone(w.RowDigests)
			w.Deferred = cloneDeferred(w.Deferred)
			if len(w.Continuation) > 0 {
				w.Continuation = append([]byte(nil), w.Continuation...)
			}
			if w.Session != nil {
				copied := *w.Session
				w.Session = &copied
			}
			if w.Split != nil {
				copied := *w.Split
				w.Split = &copied
			}
			watermarks[i] = w
		}
		stage.BatchWatermarks = watermarks
	}
	stage.BaseCursor = cloneCursor(stage.BaseCursor)
	stage.Cursor = cloneCursor(stage.Cursor)
	if len(stage.RetiredContinuation) > 0 {
		stage.RetiredContinuation = append([]byte(nil), stage.RetiredContinuation...)
	}
	stage.RetiredDeferred = cloneDeferred(stage.RetiredDeferred)
	if stage.Blocked != nil {
		copied := *stage.Blocked
		stage.Blocked = &copied
	}
	if stage.InFlightBatch != nil {
		copied := *stage.InFlightBatch
		stage.InFlightBatch = &copied
	}
	return stage
}
