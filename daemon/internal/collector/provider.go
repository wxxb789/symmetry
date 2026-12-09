package collector

import (
	"context"
	"encoding/json"
	"time"
)

type SourceRef struct {
	Kind               string
	SourceID           string
	Path               string
	NativeSessionID    string
	CWD                string
	GitBranch          string
	Origin             Origin
	WorktreeToplevel   string
	ProjectRoot        string
	Seed               *SeedLineage
	SwitchMarkerSHA256 string
	ModifiedAt         time.Time
}

// TurnDraft is one decoded native turn before scrubbing and caps. ToolTargets
// is the statically extracted path evidence used for ad-hoc scope checks.
type TurnDraft struct {
	NativeEntryID     string
	ParentEntryID     string
	Role              Role
	Model             string
	ToolName          string
	Content           string
	StructuredPayload json.RawMessage
	FilesTouched      []string
	ToolTargets       []string
	IsImportedSeed    bool
	OccurredAt        time.Time
}

// ParseDelta is one bounded incremental parse result. The engine only commits
// the proposed cursor after every batch of Turns is durably acknowledged.
type ParseDelta struct {
	Session        *CollectedSession
	IncarnationSeq int
	Rewritten      bool
	Turns          []TurnDraft
	NextOffset     int64
	PrefixSHA256   string
	FileID         string
	More           bool
	RowDigests     map[string]string
	FallbackTime   time.Time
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
		FileID:         scan.FileID,
		More:           scan.More,
	}
}

func DeltaFromSnapshot(scan SnapshotResult, drafts []TurnDraft) ParseDelta {
	return ParseDelta{
		IncarnationSeq: scan.IncarnationSeq,
		Rewritten:      scan.Rewritten,
		Turns:          drafts,
		NextOffset:     scan.NextOffset,
		PrefixSHA256:   scan.PrefixSHA256,
		FileID:         scan.FileID,
		RowDigests:     scan.RowDigests,
	}
}
