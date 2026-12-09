package collector

import (
	"encoding/json"
	"time"
)

type Role string

const (
	RoleUser       Role = "user"
	RoleAssistant  Role = "assistant"
	RoleToolCall   Role = "tool_call"
	RoleToolResult Role = "tool_result"
	RoleCompaction Role = "compaction"
)

func (r Role) Valid() bool {
	switch r {
	case RoleUser, RoleAssistant, RoleToolCall, RoleToolResult, RoleCompaction:
		return true
	default:
		return false
	}
}

// Origin distinguishes Symmetry-managed worktree runs from ad-hoc local CLI
// sessions, whose opaque tool scope cannot be proven.
type Origin string

const (
	OriginSymmetryRun Origin = "symmetry_run"
	OriginLocalAdhoc  Origin = "local_adhoc"
)

// SeedLineage records the native session history copied by a ccc continue
// switch. Turns at or below UpToTurnSeq are imported prefixes.
type SeedLineage struct {
	SourceSessionID      string
	SourceIncarnationSeq int
	UpToTurnSeq          int
}

type CollectedSession struct {
	HarnessKind      string
	HarnessVersion   string
	NativeSessionID  string
	CWD              string
	GitBranch        string
	HeadOID          string
	Title            string
	Origin           Origin
	ProjectRoot      string
	WorktreeToplevel string
	Seed             *SeedLineage
	StartedAt        time.Time
	LastActivityAt   time.Time
}

// CollectedTurn is one immutable scrubbed turn. Control assigns the durable
// turn_id; the daemon-side identity is (SessionID, IncarnationSeq, TurnSeq)
// plus ContentSHA256.
type CollectedTurn struct {
	SessionID         string          `json:"session_id"`
	IncarnationSeq    int             `json:"incarnation_seq"`
	TurnSeq           int             `json:"turn_seq"`
	NativeEntryID     string          `json:"native_entry_id,omitempty"`
	ParentEntryID     string          `json:"parent_entry_id,omitempty"`
	Role              Role            `json:"role"`
	Model             string          `json:"model,omitempty"`
	ToolName          string          `json:"tool_name,omitempty"`
	FilesTouched      []string        `json:"files_touched,omitempty"`
	FilesTouchedText  string          `json:"files_touched_text,omitempty"`
	ContentText       string          `json:"content_text"`
	ContentSHA256     string          `json:"content_sha256"`
	StructuredPayload json.RawMessage `json:"structured_payload,omitempty"`
	IsImportedSeed    bool            `json:"is_imported_seed,omitempty"`
	OccurredAt        time.Time       `json:"occurred_at"`
	ContentTruncated  bool            `json:"truncated,omitempty"`
	OmittedBytes      int             `json:"omitted_bytes,omitempty"`
}

// IncarnationState is the committed read position of one native source.
// A rewrite, truncation, or file identity change opens a new incarnation.
type IncarnationState struct {
	FileID          string `json:"file_id,omitempty"`
	IncarnationSeq  int    `json:"incarnation_seq"`
	CommittedOffset int64  `json:"committed_offset"`
	PrefixSHA256    string `json:"prefix_sha256,omitempty"`
	LastTurnSeq     int    `json:"last_turn_seq"`
}

// SourceCursor is the per-source resumable cursor. RowDigests is the bounded
// mutable-record ledger used by snapshot sources such as OpenCode.
type SourceCursor struct {
	SourceID string `json:"source_id"`
	IncarnationState
	RowDigests map[string]string `json:"row_digests,omitempty"`
}
