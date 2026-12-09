package collector

import (
	"context"
	"encoding/json"
	"time"
)

// SourceRef is one discovered native source. Origin, Binding, and
// WorktreeToplevel are empty until the authority authorizes the source; the
// discovery layer never infers them from a pathname.
type SourceRef struct {
	Kind             string
	SourceID         string
	Path             string
	NativeSessionID  string
	OwnerSessionID   string
	CWD              string
	GitBranch        string
	HarnessVersion   string
	Seed             *SeedLineage
	SwitchMarker     *SwitchMarker
	ModifiedAt       time.Time
	WorktreeToplevel string
	Binding          Binding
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
// after the owning native record completes.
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
	FallbackTime   time.Time
	Malformed      *MalformedRecord
	Unsupported    int
	// OversizedSingleLine indicates this delta came from a single line
	// exceeding MaxLocalReadBytes (Rule 2). If downstream encoding fails
	// permanently (e.g. ErrRecordExceedsBatchLimits), Engine reports the error
	// and skips past this line so one bad oversized line never deadlocks the
	// collector (Rule 3).
	OversizedSingleLine bool
}

type Provider interface {
	Kind() string
	Discover(ctx context.Context, roots []string) ([]SourceRef, error)
	ParseIncremental(ctx context.Context, ref SourceRef, cursor SourceCursor) (ParseDelta, error)
}

func DeltaFromScan(scan ScanResult, drafts []TurnDraft) ParseDelta {
	return ParseDelta{
		IncarnationSeq:      scan.IncarnationSeq,
		Rewritten:           scan.Rewritten,
		Turns:               drafts,
		NextOffset:          scan.NextOffset,
		PrefixSHA256:        scan.PrefixSHA256,
		TailSHA256:          scan.TailSHA256,
		FileID:              scan.FileID,
		More:                scan.More,
		Malformed:           scan.Malformed,
		OversizedSingleLine: scan.OversizedSingleLine,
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
