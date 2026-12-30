import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- view-ready portal projections

// These models describe exactly what `SymmetryControl.Portal.*` emits: the browser decodes
// portal responses with the validators generated from them, so a bound here must hold for
// every value Control can return.

@minValue(0)
@maxValue(9007199254740991)
scalar PortalCount extends int64;

@minValue(1)
@maxValue(9007199254740991)
scalar PortalOrdinal extends int64;

// The states a member can set on a task from the portal board.
alias PortalTaskState = "open" | "in_progress" | "in_review" | "blocked" | "done" | "archived";

// Stored task states also include the two written by the PR-review human fallback.
alias PortalStoredTaskState = PortalTaskState | "pending" | "waiting_for_human_runner";

// Present on approval rows' merge preview and bundle artifacts; empty until first recorded.
@pattern("^([0-9a-f]{64}|)$")
scalar PortalOptionalSha256 extends string;

@jsonSchema
model PortalAllowedActions {
  can_takeover: boolean;
  can_switch_agent: boolean;
  can_cancel: boolean;
  can_update_state: boolean;
  is_driver: boolean;
  disabled_reason: ("task_archived" | "task_done" | null);
}

@jsonSchema
model PortalProjectRef {
  id: Uuid;
  @maxLength(255)
  name: string;
  @maxLength(255)
  slug: string;
}

@jsonSchema
model PortalTaskView {
  id: Uuid;
  @minLength(1)
  @maxLength(275)
  reference: string;
  @minValue(0)
  @maxValue(9007199254740991)
  number: int64;
  project_id: Uuid;
  @maxLength(255)
  project_slug: (string | null);
  @maxLength(255)
  project_name: (string | null);
  @maxLength(255)
  title: string;
  state: PortalStoredTaskState;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
  execution_mode: ExecutionMode;
  mode_generation: PortalOrdinal;
  driver_user_id: (Uuid | null);
  driver_name: (string | null);
  driver_revision: PortalOrdinal;
  host_instance_id: (Uuid | null);
  workroom_id: (Uuid | null);
  @minLength(1)
  @maxLength(255)
  default_agent_profile: string;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  state_version: int64;
  allowed_actions: PortalAllowedActions;
  updated_at: (Timestamp | null);
  inserted_at: (Timestamp | null);
}

@jsonSchema
model PortalWorkroomSummary {
  id: Uuid;
  task_id: (Uuid | null);
  @minLength(1)
  @maxLength(275)
  reference: string;
  @maxLength(255)
  title: string;
  harness: "CX" | "CC" | "CP" | "OMP";
  execution_mode: ExecutionMode;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  state: "idle" | "attention";
  updated_at: (Timestamp | null);
}

@jsonSchema
model PortalBoardView {
  projects: PortalProjectRef[];
  @maxItems(200)
  tasks: PortalTaskView[];
  has_more: boolean;
  @maxLength(64)
  next_cursor: (string | null);
  @maxItems(200)
  workrooms: PortalWorkroomSummary[];
}

@jsonSchema
model PortalCreatedTaskView {
  id: Uuid;
  workroom_id: Uuid;
  project_id: Uuid;
  @minLength(1)
  @maxLength(255)
  project_slug: string;
  @minLength(1)
  @maxLength(275)
  reference: string;
  @minValue(0)
  @maxValue(9007199254740991)
  number: int64;
  @maxLength(240)
  title: string;
  state: "open";
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
  execution_mode: ExecutionMode;
  driver_user_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  @minLength(1)
  @maxLength(32)
  default_agent_profile: string;
  @minValue(1)
  @maxValue(9007199254740991)
  state_version: int64;
  allowed_actions: PortalAllowedActions;
}

@jsonSchema
model PortalTaskStateView {
  id: Uuid;
  state: PortalTaskState;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

@jsonSchema
model PortalRelayTransferSummary {
  transfer_id: Uuid;
  candidate_oid: LooseGitOid;
  @pattern("^([0-9a-f]{64}|)$")
  file_manifest_sha256: string;
  manifest: Record<unknown>;
  excluded_paths: string[];
  target_instance_id: Uuid;
  @maxLength(256)
  target_hostname: (string | null);
  target_owner_user_id: (Uuid | null);
  target_owner_name: string;
  @minLength(1)
  @maxLength(32)
  state: string;
  expires_at: (Timestamp | null);
}

@jsonSchema
model PortalTeammate {
  id: Uuid;
  display_name: string;
  email: (string | null);
}

@jsonSchema
model PortalRegisteredWorktree {
  worktree_id: Uuid;
  local_worktree_id: Sha256Hex;
  @maxLength(1024)
  display_path: (string | null);
  reported_at: (Timestamp | null);
}

@jsonSchema
model PortalOwnedInstance {
  instance_id: Uuid;
  @maxLength(256)
  hostname: string;
  @maxLength(64)
  os: string;
  @maxLength(64)
  arch: string;
  @maxItems(50)
  worktrees: PortalRegisteredWorktree[];
}

@jsonSchema
model PortalWorkroomOverviewView {
  workroom_id: Uuid;
  task_id: (Uuid | null);
  project_id: Uuid;
  @maxLength(255)
  project_slug: (string | null);
  @minLength(1)
  @maxLength(275)
  reference: string;
  @maxLength(255)
  title: string;
  state: PortalStoredTaskState;
  execution_mode: ExecutionMode;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  driver_user_id: (Uuid | null);
  driver_name: (string | null);
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  state_version: int64;
  allowed_actions: PortalAllowedActions;
  host_instance_id: (Uuid | null);
  @maxLength(256)
  host_hostname: (string | null);
  worktree_id: (Uuid | null);
  @maxLength(1024)
  worktree_path: (string | null);
  @minLength(1)
  @maxLength(255)
  default_agent_profile: string;
  @maxItems(32)
  relay_transfers: PortalRelayTransferSummary[];
  @maxItems(200)
  teammates: PortalTeammate[];
  @maxItems(32)
  owned_instances: PortalOwnedInstance[];
  gdd_stage_subject_oid: (LooseGitOid | null);
  @maxItems(32)
  active_runs: RoomActiveRunProjection[];
  @maxItems(32)
  pending_approvals: RoomPendingApprovalProjection[];
}

@jsonSchema
model PortalRelayInviteReceipt {
  workroom_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  event_seq: int64;
  invited_user_id: Uuid;
  invited_display_name: string;
  state: "invited";
  driver_transferred: boolean;
  replayed: boolean;
}

@jsonSchema
model PortalInboxCounts {
  @minValue(0)
  @maxValue(9007199254740991)
  approvals: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  attention: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  conflicts: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  relays: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  threads: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  total: int64;
}

@jsonSchema
model PortalMemoryPinView {
  note_id: Uuid;
  pinned: boolean;
  pinned_by_user_id?: (Uuid | null);
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

model PortalInboxItem {
  id: string;
  kind: string;
  title: string;
  detail: string;
  href: string;
  workroom_id: (Uuid | null);

  // Only `pending_approval` rows carry the decision identity and driver actionability.
  approval_id?: Uuid;
  run_id?: Uuid;
  turn_id?: string;
  can_act?: boolean;

  severity: "attention" | "info";
  occurred_at: (Timestamp | null);
}

@jsonSchema
model PortalInboxView {
  user_id: Uuid;
  @maxItems(500)
  items: PortalInboxItem[];
  counts: PortalInboxCounts;
}

model PortalFleetDrift is OptionalProperties<WorktreeHeartbeatDrift>;

// `harnesses` and `provenance` echo the accepted worktree heartbeat rows unchanged.
model PortalFleetInstance {
  instance_id: Uuid;
  owner_user_id: Uuid;
  member_name: string;
  instance_kind: "member" | "automation";
  hostname: string;
  os: string;
  arch: string;
  status: string;
  online: boolean;
  presence_state: "online" | "disconnected" | "unknown";
  bundle_revision_id: (Uuid | null);
  bundle_revision: (PortalOrdinal | null);
  manifest_sha256: (Sha256Hex | null);
  drift_count: PortalCount;
  drift: PortalFleetDrift;
  @maxItems(128)
  provenance: WorktreeHeartbeatProvenance[];
  @maxItems(16)
  harnesses: WorktreeHeartbeatHarnessReport[];
  reported_at: (Timestamp | null);
}

model PortalBundleArtifact {
  id: string;
  kind: "skill" | "rule" | "mcp_server" | "profile";
  scope: string;
  target_path: string;
  content_sha256: PortalOptionalSha256;
  executable: boolean;
  approved: boolean;
  approval_state: "approved" | "pending" | "not_required";
}

model PortalBundleRevision {
  revision_id: Uuid;
  revision: PortalOrdinal;
  manifest_sha256: Sha256Hex;
  git_commit_oid: LooseGitOid;
  origin: string;
  note: (string | null);
  executable_change: boolean;
  approved_by_name: (string | null);
  approved_at: (Timestamp | null);
  inserted_at: (Timestamp | null);

  // Present on `current_bundle` only; revision history carries metadata alone.
  @maxItems(500)
  artifacts?: PortalBundleArtifact[];
}

model PortalMergeProposal {
  proposal_id: string;
  instance_id: Uuid;
  hostname: string;
  owner_user_id: Uuid;
  artifact_id: string;
  target_path: string;
  state: "pending" | "consented" | "applied";
  preview_sha256: PortalOptionalSha256;
  unified_diff: string;
  base_content_sha256: PortalOptionalSha256;
  created_at: (Timestamp | null);
}

@jsonSchema
model PortalFleetView {
  team_id: Uuid;
  @maxItems(500)
  instances: PortalFleetInstance[];
  @maxItems(500)
  merge_proposals: PortalMergeProposal[];
  @maxItems(500)
  pending_approvals: PortalBundleArtifact[];
  @maxItems(500)
  revisions: PortalBundleRevision[];
  current_bundle: (PortalBundleRevision | null);
}

model PortalMemberRef {
  id: Uuid;
  display_name: string;
}

// Browse, FTS and detail reads share this row; `matching_turns` is present on FTS rows only.
model PortalArchivedSession {
  session_id: Uuid;
  native_session_id: string;
  title: string;
  harness_kind: string;
  harness_version: (string | null);
  origin: string;
  origin_kind: string;
  git_branch: (string | null);
  head_oid: (string | null);
  outcome: (string | null);
  project_id: Uuid;
  project_slug: (string | null);
  user_id: Uuid;
  member_name: string;
  turn_count: PortalCount;
  incarnation_seq: PortalOrdinal;
  started_at: (Timestamp | null);
  last_activity_at: (Timestamp | null);
  matching_turns?: PortalCount;
  files_touched: string[];
}

model PortalSearchSnippet {
  text: string;
  match_spans: [PortalCount, PortalCount][];
}

model PortalSearchTurnHit {
  turn_id: Uuid;
  session_id: Uuid;
  incarnation_seq: PortalOrdinal;
  turn_seq: PortalOrdinal;
  role: string;
  harness_kind: string;
  project_id: Uuid;
  user_id: Uuid;
  tool_name: (string | null);
  files_touched: string[];
  occurred_at: (Timestamp | null);
  snippet: PortalSearchSnippet;
  match_field: "content_text" | "tool_name" | "files_touched" | "metadata";
  matched_in: "content_text" | "tool_name" | "files_touched" | "metadata";
  portal_path: string;
}

@jsonSchema
model PortalArchiveSessionsView {
  mode: "browse" | "search";
  query: string;
  @maxItems(200)
  projects: PortalProjectRef[];
  @maxItems(200)
  members: PortalMemberRef[];
  @maxItems(200)
  sessions: PortalArchivedSession[];
  @maxItems(200)
  turn_hits: PortalSearchTurnHit[];
  has_more: boolean;
  @maxLength(64)
  next_cursor: (string | null);
  turns_has_more: boolean;
  @maxLength(64)
  turns_next_cursor: (string | null);
}

model PortalArchivedTurn {
  turn_id: Uuid;
  session_id: Uuid;
  incarnation_seq: PortalOrdinal;
  turn_seq: PortalOrdinal;
  role: string;
  `model`: (string | null);
  tool_name: (string | null);
  files_touched: string[];
  content_text: string;
  is_quarantined: boolean;
  is_imported_seed: boolean;
  occurred_at: (Timestamp | null);
}

@jsonSchema
model PortalSessionTurnsView {
  session: PortalArchivedSession;
  @maxItems(500)
  turns: PortalArchivedTurn[];
  has_older: boolean;
  has_newer: boolean;

  // Null when the requested window holds no turns.
  window_start_seq: (PortalCount | null);
  window_end_seq: (PortalCount | null);
}

model PortalMemoryCitation {
  turn_id: Uuid;
  session_id: Uuid;
  incarnation_seq: PortalOrdinal;
  turn_seq: PortalOrdinal;
  excerpt: string;
}

model PortalMemoryRevision {
  revision_id: Uuid;
  revision: PortalOrdinal;
  title: string;
  summary_line: string;
  body_markdown: string;
  authored_by_kind: string;
  human_verified: boolean;
  disposition: "proposed" | "approved" | "rejected" | "superseded";
  inserted_at: (Timestamp | null);
  citations: PortalMemoryCitation[];
}

model PortalMemoryNote {
  note_id: Uuid;
  project_id: Uuid;
  slug: string;
  category: string;
  state: string;
  lock_version: PortalOrdinal;
  pinned: boolean;
  pinned_by_user_id: (Uuid | null);
  superseded_by_note_id: (Uuid | null);
  updated_at: (Timestamp | null);
  revision_count: PortalCount;
  current_revision: (PortalMemoryRevision | null);
  pending_proposals: PortalMemoryRevision[];
  revisions: PortalMemoryRevision[];
}

@jsonSchema
model PortalMemoryNotesView {
  @maxItems(200)
  notes: PortalMemoryNote[];
  has_more: boolean;
  @maxLength(64)
  next_cursor: (string | null);
}

@jsonSchema
model PortalMemoryNoteRevisionsView {
  note_id: Uuid;
  @maxItems(200)
  revisions: PortalMemoryRevision[];
  has_more: boolean;
  @maxLength(64)
  next_cursor: (string | null);
}
