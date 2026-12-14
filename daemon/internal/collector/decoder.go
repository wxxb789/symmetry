package collector

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrDeferredTransient marks a deferred draft that could not be materialized
// because of a transient source read failure. The engine preserves the entry
// (and every later queued entry) and fences progress so a retry re-emits the
// exact FIFO order.
var ErrDeferredTransient = errors.New("collector: transient deferred materialization failure")

// ErrDeferredTerminal marks a deferred draft whose native record no longer
// matches its recorded digest or cannot be decoded. The engine retires it and
// reports it through the unsupported-record diagnostic instead of stalling.
var ErrDeferredTerminal = errors.New("collector: terminal deferred materialization failure")

// ErrDeferredBudgetExceeded reports that a decoder queued more deferred
// segments than the bounded durable queue permits.
var ErrDeferredBudgetExceeded = errors.New("collector: deferred queue exceeds budget")

const (
	maxDeferredSegments = 512
	maxDeferredBytes    = 512 << 10
)

// DeferredSegment is one draft whose emission is suspended until a
// decoder-declared boundary. The engine owns Offset, EndOffset, and SHA256 (the
// exact native record provenance) and re-reads and verifies the record bytes at
// flush time; Key, Group, and Payload are decoder-owned and must never contain
// raw transcript text.
type DeferredSegment struct {
	Key       string          `json:"k"`
	Group     string          `json:"g,omitempty"`
	Offset    int64           `json:"o"`
	EndOffset int64           `json:"eo,omitempty"`
	SHA256    string          `json:"h,omitempty"`
	Payload   json.RawMessage `json:"p,omitempty"`
}

// DeferredView exposes the live deferral queue to a decoder without leaking
// engine checkpoints.
type DeferredView interface {
	Total() int
	Count(group string) int
	Has(key string) bool
}

// DecodeRecordContext carries engine-owned per-record facts.
type DecodeRecordContext struct {
	// IsolatedOversized is true when this record is the single isolated line of
	// a delta that exceeded the per-poll byte budget.
	IsolatedOversized bool
	// Deferred is the live queue observed before this record is applied.
	Deferred DeferredView
}

// FlushRequest selects deferred segments ready to be emitted. When All is
// false the engine flushes every segment whose Group differs from Group.
type FlushRequest struct {
	Group string
	All   bool
}

// DecodeStep is one record's decoder output. Drafts are emittable as-is; the
// engine stamps every native checkpoint onto them.
type DecodeStep struct {
	Drafts []TurnDraft
	Defer  []DeferredSegment
	// Cancel drops matching queued segments (for example a canonical record that
	// pairs with an earlier deferred fallback).
	Cancel []string
	// Flush drains eligible deferred segments at this record boundary.
	Flush *FlushRequest
	// ResumeAfterFlush applies a boundary transition (for example a new native
	// turn identity) only after the flush succeeds.
	ResumeAfterFlush func()
	// HoldAfterFlush leaves the record unconsumed: the engine emits the flush
	// result, rewinds to this record's start, and reports More when the flush
	// completes so the isolated oversized line is retried by a later poll.
	HoldAfterFlush bool
	Session        *CollectedSession
	State          DecoderState
}

// DecoderState is opaque, bounded, plaintext-free continuation state owned by a
// decoder. The engine persists it verbatim and never interprets it.
type DecoderState = json.RawMessage

// Materialized is one deferred draft rebuilt from its exact native bytes.
type Materialized struct {
	Draft        TurnDraft
	Continuation DecoderState
	Session      *CollectedSession
}

// DecoderSession is one decoder instance scoped to a single source scan. Decode
// is a pure record-scoped transform; the engine owns every file offset,
// digest, split-record checkpoint, and deferred-emission stamp. Decoders that
// emit deferred segments additionally implement DeferredDecoderSession.
type DecoderSession interface {
	Decode(record Record, ctx DecodeRecordContext) (DecodeStep, error)
	Continuation() DecoderState
	Session() *CollectedSession
	Unsupported() int
}

// DeferredDecoderSession is the optional capability implemented by decoders
// that participate in engine-owned deferred emission (for example Codex
// fallback reconstruction).
type DeferredDecoderSession interface {
	DecoderSession
	// Finish runs the end-of-scan phase (for example an EOF flush request).
	Finish(hasMore bool, ctx DecodeRecordContext) (DecodeStep, error)
	// Materialize rebuilds one deferred draft from the exact digest-verified
	// native record bytes.
	Materialize(segment DeferredSegment, line []byte) (Materialized, error)
	// Reconcile applies deferred segments emitted before an already-recorded
	// draft to that draft's stored continuation so partial-ACK resumption never
	// replays or drops them.
	Reconcile(continuation DecoderState, emitted []DeferredSegment) (DecoderState, error)
	// ApplyDeferredCredits records deferred segments that were materialized by a
	// separate scan-start session so the live continuation suppresses their later
	// canonical mirrors exactly once.
	ApplyDeferredCredits(segments []DeferredSegment)
}

// LineDecoder opens one decoder session for a JSONL transcript source.
type LineDecoder interface {
	Kind() string
	Open(ref SourceRef, cursor SourceCursor, rewritten bool) (DecoderSession, error)
}

// SnapshotRow is one candidate row of a mutable native snapshot.
type SnapshotRow struct {
	ID      string
	Version string
	Line    []byte
}

// SnapshotSource is the engine-owned polling seam for mutable-row sources such
// as SQLite tables. The engine owns the row-digest ledger, canonical winner
// selection, pagination, and decode drive; the source only opens one stable
// native generation.
type SnapshotSource interface {
	// OpenGeneration binds one consistent native snapshot for ref.
	OpenGeneration(ctx context.Context, ref SourceRef, cursor SourceCursor) (SnapshotGeneration, error)
}

// SnapshotGeneration is one stable read-only view of a mutable-row source.
type SnapshotGeneration interface {
	// Rows returns every candidate row in the source's scan window.
	Rows(ctx context.Context) ([]SnapshotRow, error)
	// PageRows and PageBytes bound one emitted page.
	PageRows() int
	PageBytes() int64
	// Continuation returns the decoder-independent source watermark to persist
	// for the rows actually committed in this page.
	Continuation(committed []SnapshotRow) json.RawMessage
	// Session returns the authoritative native session snapshot for this
	// generation; the engine merges it over the decoder's session view.
	Session() *CollectedSession
	FileID() string
	// Prunable is true only when Rows covers the complete active row set, so a
	// vanished row may be removed from the durable ledger.
	Prunable() bool
	Close() error
}
