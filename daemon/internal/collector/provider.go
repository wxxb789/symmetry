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
type TurnDraft struct {
	NativeEntryID     string
	ParentEntryID     string
	Role              Role
	Model             string
	ToolName          string
	ToolClass         ToolClass
	Content           string
	StructuredPayload json.RawMessage
	FilesTouched      []string
	ToolTargets       []ToolTarget
	TargetOverflow    bool
	NativeSeedHint    bool
	OccurredAt        time.Time
	SourceOffsetEnd   int64
	SnapshotRowKey    string
	SnapshotRowDigest string
}

// ParseDelta is one bounded incremental parse result. The engine only commits
// the proposed cursor after every batch of Turns is durably acknowledged.
// Continuation is provider-owned state carried with the cursor so a call/result
// pair or an imported prefix split across scans is not lost.
type ParseDelta struct {
	Session        *CollectedSession
	IncarnationSeq int
	Rewritten      bool
	Turns          []TurnDraft
	NextOffset     int64
	PrefixSHA256   string
	TailSHA256     string
	FileID         string
	More           bool
	RowDigests     map[string]RowDigest
	Continuation   json.RawMessage
	FallbackTime   time.Time
	Malformed      *MalformedRecord
	Unsupported    int
}

type Provider interface {
	Kind() string
	Discover(ctx context.Context, roots []string) ([]SourceRef, error)
	ParseIncremental(ctx context.Context, ref SourceRef, cursor SourceCursor) (ParseDelta, error)
}

func DeltaFromScan(scan ScanResult, drafts []TurnDraft) ParseDelta {
	return ParseDelta{
		IncarnationSeq: scan.IncarnationSeq,
		Rewritten:      scan.Rewritten,
		Turns:          drafts,
		NextOffset:     scan.NextOffset,
		PrefixSHA256:   scan.PrefixSHA256,
		TailSHA256:     scan.TailSHA256,
		FileID:         scan.FileID,
		More:           scan.More,
		Malformed:      scan.Malformed,
	}
}

func DeltaFromSnapshot(scan SnapshotResult, drafts []TurnDraft) ParseDelta {
	return ParseDelta{
		IncarnationSeq: scan.IncarnationSeq,
		Rewritten:      scan.Rewritten,
		Turns:          drafts,
		NextOffset:     scan.NextOffset,
		PrefixSHA256:   scan.PrefixSHA256,
		TailSHA256:     scan.TailSHA256,
		FileID:         scan.FileID,
		More:           scan.More,
		RowDigests:     scan.RowDigests,
		Malformed:      scan.Malformed,
	}
}
