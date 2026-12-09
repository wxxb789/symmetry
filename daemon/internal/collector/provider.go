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
	SidechainID      string
	CWD              string
	GitBranch        string
	HarnessVersion   string
	Seed             *SeedLineage
	SwitchMarker     *SwitchMarker
	ModifiedAt       time.Time
	WorktreeToplevel string
	Binding          Binding
}

// TurnDraft is one decoded native turn before scrubbing and caps. ToolClass is
// the provider's native classification of the tool; ToolTargets is the
// statically extracted path evidence used for ad-hoc scope checks.
// TargetOverflow indicates that target extraction encountered more targets than
// the limit or malformed target fields; ad-hoc scope must fail closed.
// AllowMissingTarget is true only for built-in write/edit/create tools where a
// nonexistent leaf inside a proven parent directory is legitimate.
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
	ToolTargets        []string
	TargetOverflow     bool
	AllowMissingTarget bool
	IsImportedSeed     bool
	OccurredAt         time.Time
}

// ParseDelta is one bounded incremental parse result. The engine only commits
// the proposed cursor after every batch of Turns is durably acknowledged.
// Continuation is provider-owned state carried with the cursor so a call/result
// pair or an imported prefix split across scans is not lost.
type ParseDelta struct {
	Session            *CollectedSession
	IncarnationSeq     int
	Rewritten          bool
	Turns              []TurnDraft
	NextOffset         int64
	PrefixSHA256       string
	TailSHA256         string
	FileID             string
	More               bool
	SnapshotGeneration string
	PageOffset         int64
	RowDigests         map[string]RowDigest
	Continuation       json.RawMessage
	FallbackTime       time.Time
	Malformed          *MalformedRecord
	Unsupported        int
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
		IncarnationSeq:     scan.IncarnationSeq,
		Rewritten:          scan.Rewritten,
		Turns:              drafts,
		NextOffset:         scan.NextOffset,
		PrefixSHA256:       scan.PrefixSHA256,
		TailSHA256:         scan.TailSHA256,
		FileID:             scan.FileID,
		More:               scan.More,
		SnapshotGeneration: scan.SnapshotGeneration,
		PageOffset:         scan.PageOffset,
		RowDigests:         scan.RowDigests,
		Malformed:          scan.Malformed,
	}
}
