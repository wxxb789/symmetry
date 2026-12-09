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

// Origin distinguishes a daemon-managed run worktree from an ad-hoc local CLI
// session. Only a discovered source with an authority-verified binding is
// uploaded at all.
type Origin string

const (
	OriginSymmetryRun Origin = "symmetry_run"
	OriginLocalAdhoc  Origin = "local_adhoc"
)

func (o Origin) Valid() bool {
	return o == OriginSymmetryRun || o == OriginLocalAdhoc
}

// SeedLineage is an authoritative ccc-switch receipt verified against a trusted
// SwitchReceiptStore: the source session, its incarnation, and the imported
// prefix expressed in target collected-turn coordinates or content/entry
// digests bound to target incarnation 1.
type SeedLineage struct {
	SwitchID             string   `json:"switch_id,omitempty"`
	ReceiptSHA256        string   `json:"receipt_sha256,omitempty"`
	SourceSessionID      string   `json:"source_session_id,omitempty"`
	SourceIncarnationSeq int      `json:"source_incarnation_seq,omitempty"`
	TargetSessionID      string   `json:"target_session_id,omitempty"`
	UpToTurnSeq          int      `json:"up_to_turn_seq,omitempty"`
	EntryDigests         []string `json:"entry_digests,omitempty"`
}

// Binding is the uploadable provenance of one source. Control derives human or
// automation attribution server-side from the authenticated instance; the
// collector never sends local filesystem paths as authority.
type Binding struct {
	Origin         Origin `json:"origin"`
	RepositorySlug string `json:"repository_slug,omitempty"`
	RunID          string `json:"run_id,omitempty"`
}

type CollectedSession struct {
	HarnessKind     string    `json:"harness_kind,omitempty"`
	HarnessVersion  string    `json:"harness_version,omitempty"`
	NativeSessionID string    `json:"native_session_id,omitempty"`
	OwnerSessionID  string    `json:"owner_session_id,omitempty"`
	GitBranch       string    `json:"git_branch,omitempty"`
	Title           string    `json:"title,omitempty"`
	StartedAt       time.Time `json:"started_at,omitempty"`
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

// RowDigest is the bounded mutable-row ledger entry for snapshot sources. The
// version keeps a revendored identical digest from re-emitting evidence.
type RowDigest struct {
	Digest  string `json:"digest"`
	Version string `json:"version,omitempty"`
}

// IncarnationState is the committed read position of one native source. A
// rewrite, truncation, or file identity change opens a new incarnation and
// drops the provider continuation that belonged to the previous file content.
type IncarnationState struct {
	FileID          string          `json:"file_id,omitempty"`
	IncarnationSeq  int             `json:"incarnation_seq"`
	CommittedOffset int64           `json:"committed_offset"`
	PrefixSHA256    string          `json:"prefix_sha256,omitempty"`
	TailSHA256      string          `json:"tail_sha256,omitempty"`
	LastTurnSeq     int             `json:"last_turn_seq"`
	Continuation    json.RawMessage `json:"continuation,omitempty"`
}

// SourceCursor is the per-source resumable cursor. Revision provides the
// compare-and-swap token that stops a stale pass from committing over a newer
// one. SnapshotGeneration and PageOffset coordinate multi-page snapshot scans;
// RowDigests holds the committed canonical state per row id.
type SourceCursor struct {
	SourceID string `json:"source_id"`
	Revision uint64 `json:"revision"`
	IncarnationState
	SnapshotGeneration string               `json:"snapshot_generation,omitempty"`
	PageOffset         int64                `json:"page_offset,omitempty"`
	RowDigests         map[string]RowDigest `json:"row_digests,omitempty"`
	Session            *CollectedSession    `json:"session,omitempty"`
}
