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
// prefix expressed in target collected-turn coordinates or authenticated
// (role, native_entry_id, full_scrubbed_sha256) entry digests bound to an
// explicit target incarnation (always incarnation 1).
type SeedLineage struct {
	SwitchID             string   `json:"switch_id,omitempty"`
	ReceiptSHA256        string   `json:"receipt_sha256,omitempty"`
	SourceSessionID      string   `json:"source_session_id,omitempty"`
	SourceHarnessKind    string   `json:"source_harness_kind,omitempty"`
	SourceIncarnationSeq int      `json:"source_incarnation_seq,omitempty"`
	TargetSessionID      string   `json:"target_session_id,omitempty"`
	TargetIncarnationSeq int      `json:"target_incarnation_seq,omitempty"`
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

const (
	ArchiveIngestSchemaVersion = "symmetry.v2.archive_ingest_request"
	DefaultInstanceID          = "00000000-0000-0000-0000-000000000000"
)

// ArchiveIngestRequest is the binding v2 wire envelope matching
// contracts/generated/schemas/archive-ingest-request.schema.json with additionalProperties=false.
type ArchiveIngestRequest struct {
	SchemaVersion string                 `json:"schema_version"`
	BatchID       string                 `json:"batch_id"`
	InstanceID    string                 `json:"instance_id"`
	Sessions      []ArchiveIngestSession `json:"sessions"`
}

// ArchiveIngestSession is one session entry inside ArchiveIngestRequest.
type ArchiveIngestSession struct {
	NativeSessionID          string              `json:"native_session_id"`
	HarnessKind              string              `json:"harness_kind"`
	Origin                   Origin              `json:"origin"`
	RepositorySlug           string              `json:"repository_slug,omitempty"`
	RunID                    string              `json:"run_id,omitempty"`
	GitBranch                string              `json:"git_branch,omitempty"`
	HeadOID                  string              `json:"head_oid,omitempty"`
	StartedAt                string              `json:"started_at"`
	LastActivityAt           string              `json:"last_activity_at"`
	Outcome                  string              `json:"outcome,omitempty"`
	SeededFromSessionID      string              `json:"seeded_from_session_id,omitempty"`
	SeededFromHarnessKind    string              `json:"seeded_from_harness_kind,omitempty"`
	SeededFromIncarnationSeq *int                `json:"seeded_from_incarnation_seq,omitempty"`
	SeededUpToTurnSeq        *int                `json:"seeded_up_to_turn_seq,omitempty"`
	Turns                    []ArchiveIngestTurn `json:"turns"`
}

// ArchiveIngestTurn is one turn entry inside ArchiveIngestSession, strictly
// limited to the fields allowed by contracts/generated/schemas/archive-ingest-request.schema.json.
type ArchiveIngestTurn struct {
	IncarnationSeq    int             `json:"incarnation_seq"`
	TurnSeq           int             `json:"turn_seq"`
	NativeEntryID     string          `json:"native_entry_id,omitempty"`
	ParentEntryID     string          `json:"parent_entry_id,omitempty"`
	Role              Role            `json:"role"`
	Model             string          `json:"model,omitempty"`
	ToolName          string          `json:"tool_name,omitempty"`
	FilesTouched      []string        `json:"files_touched,omitempty"`
	ContentText       string          `json:"content_text"`
	ContentSHA256     string          `json:"content_sha256"`
	StructuredPayload json.RawMessage `json:"structured_payload,omitempty"`
	ContentTruncated  bool            `json:"content_truncated,omitempty"`
	OmittedBytes      int             `json:"omitted_bytes,omitempty"`
	InputTokens       int64           `json:"input_tokens,omitempty"`
	OutputTokens      int64           `json:"output_tokens,omitempty"`
	CostMicroUSD      int64           `json:"cost_microusd,omitempty"`
	IsImportedSeed    bool            `json:"is_imported_seed,omitempty"`
	OccurredAt        string          `json:"occurred_at,omitempty"`
}

type CollectedSession struct {
	HarnessKind     string    `json:"harness_kind,omitempty"`
	HarnessVersion  string    `json:"harness_version,omitempty"`
	NativeSessionID string    `json:"native_session_id,omitempty"`
	OwnerSessionID  string    `json:"owner_session_id,omitempty"`
	GitBranch       string    `json:"git_branch,omitempty"`
	HeadOID         string    `json:"head_oid,omitempty"`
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

// RowDigest is the bounded mutable-row ledger entry for snapshot sources, keyed
// by an opaque SHA-256 hash of the native row id so raw native identifiers are
// never persisted unsanitized in cursor state.
type RowDigest struct {
	Digest string `json:"digest"`
}

// SplitRecordCheckpoint records an opaque intra-record turn offset when a
// single native record fans out across multiple upload batches (>100 turns or
// wire size caps) and partial ACK occurs before revocation/readmission (P2-2).
// On readmission at the exact (IncarnationSeq, RecordOffset / RecordRowKey),
// turn assembly skips the already-ACKed draft prefix and continues strictly at
// the next unacknowledged turn_seq.
type SplitRecordCheckpoint struct {
	RecordOffset  int64  `json:"ro,omitempty"`
	RecordRowKey  string `json:"rk,omitempty"`
	RecordDigest  string `json:"rd,omitempty"`
	AckedSubTurns int    `json:"ast,omitempty"`
}

// IncarnationState is the committed read position of one native source. A
// rewrite, truncation, or file identity change opens a new incarnation and
// drops the provider continuation that belonged to the previous file content.
type IncarnationState struct {
	FileID          string                 `json:"file_id,omitempty"`
	IncarnationSeq  int                    `json:"incarnation_seq"`
	CommittedOffset int64                  `json:"committed_offset"`
	PrefixSHA256    string                 `json:"prefix_sha256,omitempty"`
	TailSHA256      string                 `json:"tail_sha256,omitempty"`
	LastTurnSeq     int                    `json:"last_turn_seq"`
	Continuation    json.RawMessage        `json:"continuation,omitempty"`
	Deferred        []DeferredSegment      `json:"deferred,omitempty"`
	SplitCheckpoint *SplitRecordCheckpoint `json:"split_checkpoint,omitempty"`
}

// SourceCursor is the per-source resumable cursor. Revision provides the
// compare-and-swap token that stops a stale pass from committing over a newer
// one. RowDigests holds the committed canonical state per hashed row id.
type SourceCursor struct {
	SourceID string `json:"source_id"`
	Revision uint64 `json:"revision"`
	IncarnationState
	RowDigests map[string]RowDigest `json:"row_digests,omitempty"`
	Session    *CollectedSession    `json:"session,omitempty"`
}
