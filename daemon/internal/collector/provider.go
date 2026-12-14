package collector

import (
	"context"
	"encoding/json"
	"time"
)

// SourceRef is one discovered native source. Origin, Binding, and
// WorktreeToplevel are empty until the authority authorizes the source; the
// discovery layer never infers them from a pathname.
//
// DiscoveryFileID and DiscoveryHeaderSHA256 bind discovery-time authorization
// to the exact file identity and header line that yielded the CWD/session
// metadata. Parsers verify these on the opened handle before emitting turns so
// a pathname swap or header rewrite after discovery aborts instead of emitting
// an unenrolled checkout under a stale repository binding.
type SourceRef struct {
	Kind                  string
	SourceID              string
	Path                  string
	NativeSessionID       string
	OwnerSessionID        string
	CWD                   string
	GitBranch             string
	HarnessVersion        string
	DiscoveryFileID       string
	DiscoveryHeaderSHA256 string
	Seed                  *SeedLineage
	SwitchMarker          *SwitchMarker
	ModifiedAt            time.Time
	WorktreeToplevel      string
	Binding               Binding
}

// ToolTarget is one statically extracted path operand of a tool call.
// AllowMissing is true only for creation-capable operands (e.g. write/create
// target, apply_patch Add File, or Move to destination), never for reads,
// deletes, or move sources.
type ToolTarget struct {
	Path         string
	AllowMissing bool
}

// TurnDraft is one decoded native turn before scrubbing and caps. ToolClass is
// the provider's native classification of the tool; ToolTargets is the
// statically extracted per-operand path evidence used for ad-hoc scope checks.
// TargetOverflow indicates that target extraction encountered more targets than
// the limit or malformed target fields; ad-hoc scope must fail closed.
// NativeSeedHint records an unverified provider-local seed indicator; it NEVER
// grants authoritative CollectedTurn.IsImportedSeed without a verified receipt.
// SourceOffsetEnd records the byte offset immediately after the JSONL record
// that produced this turn (when known), and SnapshotRowKey/SnapshotRowDigest
// record the snapshot row checkpoint contributed by this turn so partial-ACK
// outbox revocation can advance the durable cursor to the exact committed
// prefix of the last acknowledged batch.
// SourcePrefixSHA256 and SourceTailSHA256 carry the parser-bound head/tail
// digests at SourceOffsetEnd from the same verified read generation;
// RecordContinuation carries the provider continuation snapshot immediately
// after the owning native record completes. Every one of these checkpoint
// fields is stamped exclusively by the collector engine after RecordDecoder
// output: decoders must never set them.
type TurnDraft struct {
	NativeEntryID      string
	ParentEntryID      string
	Role               Role
	Model              string
	ToolName           string
	ToolClass          ToolClass
	Content            string
	StructuredPayload  json.RawMessage
	FilesTouched       []string
	ToolTargets        []ToolTarget
	TargetOverflow     bool
	NativeSeedHint     bool
	OccurredAt         time.Time
	SourceOffsetEnd    int64
	SourcePrefixSHA256 string
	SourceTailSHA256   string
	// SourceRecordDigest is an opaque SHA-256 revision digest of the native
	// JSONL record that produced this draft (when known), used by
	// SplitRecordCheckpoint so a revised record never inherits a stale skip
	// count.
	SourceRecordDigest string
	// OriginOffsetEnd records the exact byte end offset of the native JSONL
	// record that produced this draft when distinct from the replay checkpoint
	// SourceOffsetEnd (for example, a deferred fallback event queued on a
	// specific native line and flushed at a later boundary or EOF). When zero,
	// Rule 3 provenance falls back to SourceOffsetEnd for non-deferred drafts.
	OriginOffsetEnd    int64
	RecordContinuation json.RawMessage
	// DeferredCheckpoint is true when this draft was emitted from a provider's
	// deferred flush queue (rather than sharing an indivisible native record).
	// Each deferred draft carries its own exact RecordContinuation snapshot
	// (paired with the verified scan/boundary byte offset and digests) so
	// batching can split across wire limits (turns, 2 MiB, 512 KiB) and
	// partial-ACK watermarks advance exact deferred-queue progress without
	// rewinding or false atomic grouping.
	DeferredCheckpoint bool
	// RecordSession, when non-nil, carries the exact watermark-scoped session
	// metadata snapshot effective at this draft's checkpoint (P2-R10e). When
	// present on drafts in a delta, each encoded batch and partial-ACK
	// reconciliation uses the metadata effective at that batch's last turn
	// instead of leaking final-delta suffix metadata into earlier batches.
	RecordSession     *CollectedSession
	SnapshotRowKey    string
	SnapshotRowDigest string
}

// ParseDelta is one bounded incremental parse result. The engine only commits
// the proposed cursor after every batch of Turns is durably acknowledged.
// Continuation is provider-owned state carried with the cursor so a call/result
// pair or an imported prefix split across scans is not lost.
// Incomplete is true when a snapshot scan encountered a malformed or
// unterminated tail and must not persist cursor or session state.
type ParseDelta struct {
	Session        *CollectedSession
	IncarnationSeq int
	Rewritten      bool
	Incomplete     bool
	Turns          []TurnDraft
	NextOffset     int64
	PrefixSHA256   string
	TailSHA256     string
	FileID         string
	More           bool
	RowDigests     map[string]RowDigest
	PrunedRowKeys  []string
	Continuation   json.RawMessage
	// Deferred is the exact engine-owned deferred-emission queue remaining
	// after this delta. Decoders never read or write it.
	Deferred []DeferredSegment
	// TurnDeferred carries the per-draft deferred queue checkpoint parallel to
	// Turns. It is engine-owned and never set by decoders.
	TurnDeferred [][]DeferredSegment
	FallbackTime time.Time
	Malformed    *MalformedRecord
	Unsupported  int
	// OversizedSingleLine indicates this delta came from a single line
	// exceeding MaxLocalReadBytes (Rule 2). If downstream encoding fails
	// permanently (e.g. ErrRecordExceedsBatchLimits), Engine reports the error
	// and skips past this line so one bad oversized line never deadlocks the
	// collector (Rule 3).
	OversizedSingleLine bool
	// RetiredContinuation, when HasRetiredCont is true on an
	// OversizedSingleLine delta, is the exact provider continuation to commit
	// if this isolated oversized record is retired with zero ACKs (Rule 3). It
	// preserves pre-existing provider state while excluding unacknowledged side
	// effects (such as Codex PublishedEvents credits) that only belong to an
	// accepted turn.
	RetiredContinuation json.RawMessage
	HasRetiredCont      bool
	// RetiredDeferred is the deferred queue to commit together with
	// RetiredContinuation when an isolated oversized record is retired.
	RetiredDeferred []DeferredSegment
	// OversizedRecordOffsetEnd records the exact byte end offset of the
	// isolated oversized single-line record when OversizedSingleLine is true.
	// Rule 3 retirement is ONLY permitted for drafts/batches whose exact
	// native-record provenance matches this isolated oversized line (never for
	// older deferred fallback drafts flushed while scanning it).
	OversizedRecordOffsetEnd int64
	// LocalBudgetStopped indicates the scan stopped because the 64 MiB local
	// per-poll byte threshold was hit (Rule 1) or an oversized single line was
	// isolated (Rule 2). Engine stops the current Sync poll for this source and
	// leaves remaining lines for the next authoritative Sync poll.
	LocalBudgetStopped bool
}

type Provider interface {
	Kind() string
	Discover(ctx context.Context, roots []string) ([]SourceRef, error)
	ParseIncremental(ctx context.Context, ref SourceRef, cursor SourceCursor, budget *PollBudget) (ParseDelta, error)
}

func DeltaFromScan(scan ScanResult, drafts []TurnDraft) ParseDelta {
	var oversizedEnd int64
	if scan.OversizedSingleLine && len(scan.Records) == 1 {
		oversizedEnd = scan.Records[0].EndOffset
	}
	return ParseDelta{
		IncarnationSeq:           scan.IncarnationSeq,
		Rewritten:                scan.Rewritten,
		Turns:                    drafts,
		NextOffset:               scan.NextOffset,
		PrefixSHA256:             scan.PrefixSHA256,
		TailSHA256:               scan.TailSHA256,
		FileID:                   scan.FileID,
		More:                     scan.More,
		Malformed:                scan.Malformed,
		OversizedSingleLine:      scan.OversizedSingleLine,
		OversizedRecordOffsetEnd: oversizedEnd,
		LocalBudgetStopped:       scan.LocalBudgetStopped,
	}
}

func DeltaFromSnapshot(scan SnapshotResult, drafts []TurnDraft) ParseDelta {
	return ParseDelta{
		IncarnationSeq: scan.IncarnationSeq,
		Rewritten:      scan.Rewritten,
		Incomplete:     scan.Incomplete,
		Turns:          drafts,
		NextOffset:     scan.NextOffset,
		PrefixSHA256:   scan.PrefixSHA256,
		TailSHA256:     scan.TailSHA256,
		FileID:         scan.FileID,
		More:           scan.More,
		RowDigests:     scan.RowDigests,
		PrunedRowKeys:  scan.PrunedRowKeys,
		Malformed:      scan.Malformed,
	}
}
