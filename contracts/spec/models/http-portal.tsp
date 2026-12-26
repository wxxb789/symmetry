import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- view-ready portal projections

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
  @maxLength(120)
  name?: (string | null);
  @maxLength(64)
  slug?: (string | null);
}

@jsonSchema
model PortalTaskView {
  id: Uuid;
  @minLength(1)
  @maxLength(64)
  reference: string;
  @minValue(0)
  @maxValue(9007199254740991)
  number: int64;
  project_id: Uuid;
  @maxLength(64)
  project_slug?: (string | null);
  @maxLength(120)
  project_name?: (string | null);
  @maxLength(240)
  title: string;
  @minLength(1)
  @maxLength(32)
  state: string;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
  execution_mode: ExecutionMode;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation?: (int64 | null);
  driver_user_id?: (Uuid | null);
  @maxLength(120)
  driver_name?: (string | null);
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision?: (int64 | null);
  host_instance_id?: (Uuid | null);
  workroom_id?: (Uuid | null);
  @minLength(1)
  @maxLength(32)
  default_agent_profile: string;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  state_version: int64;
  allowed_actions: PortalAllowedActions;
  updated_at?: (Timestamp | null);
  inserted_at?: (Timestamp | null);
}

@jsonSchema
model PortalWorkroomSummary {
  id: Uuid;
  task_id?: (Uuid | null);
  @minLength(1)
  @maxLength(64)
  reference: string;
  @maxLength(240)
  title: string;
  @minLength(1)
  @maxLength(8)
  harness: string;
  execution_mode: ExecutionMode;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minLength(1)
  @maxLength(32)
  state: string;
  updated_at?: (Timestamp | null);
}

@jsonSchema
model PortalBoardView {
  @maxItems(200)
  projects: PortalProjectRef[];
  @maxItems(200)
  tasks: PortalTaskView[];
  has_more: boolean;
  @maxLength(64)
  next_cursor?: (string | null);
  @maxItems(200)
  workrooms: PortalWorkroomSummary[];
}

@jsonSchema
model PortalCreatedTaskView {
  id: Uuid;
  workroom_id: Uuid;
  project_id: Uuid;
  @minLength(1)
  @maxLength(64)
  project_slug: string;
  @minLength(1)
  @maxLength(64)
  reference: string;
  @minValue(0)
  @maxValue(9007199254740991)
  number: int64;
  @maxLength(240)
  title: string;
  @minLength(1)
  @maxLength(32)
  state: string;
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
  @minLength(1)
  @maxLength(32)
  state: string;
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
  target_hostname?: (string | null);
  target_owner_user_id?: (Uuid | null);
  @maxLength(120)
  target_owner_name: string;
  @minLength(1)
  @maxLength(32)
  state: string;
  expires_at?: (Timestamp | null);
}

@jsonSchema
model PortalTeammate {
  id: Uuid;
  @maxLength(120)
  display_name: string;
  @maxLength(256)
  email?: (string | null);
}

@jsonSchema
model PortalRegisteredWorktree {
  worktree_id: Uuid;
  local_worktree_id: Sha256Hex;
  @maxLength(1024)
  display_path?: (string | null);
  reported_at?: (Timestamp | null);
}

@jsonSchema
model PortalOwnedInstance {
  instance_id: Uuid;
  @maxLength(256)
  hostname?: (string | null);
  @maxLength(64)
  os?: (string | null);
  @maxLength(64)
  arch?: (string | null);
  @maxItems(50)
  worktrees: PortalRegisteredWorktree[];
}

@jsonSchema
model PortalActiveRun {
  run_id: Uuid;
  @minLength(1)
  @maxLength(32)
  access_mode: string;
  @maxLength(128)
  agent_profile?: (string | null);
  @maxLength(256)
  active_turn_id?: (string | null);
  @minLength(1)
  @maxLength(64)
  state: string;
}

@jsonSchema
model PortalPendingApproval {
  approval_id: Uuid;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(64)
  status: string;
  payload: Record<unknown>;
  requested_at?: (Timestamp | null);
}

@jsonSchema
model PortalWorkroomOverviewView {
  workroom_id: Uuid;
  task_id?: (Uuid | null);
  project_id: Uuid;
  @maxLength(64)
  project_slug?: (string | null);
  @minLength(1)
  @maxLength(64)
  reference: string;
  @maxLength(240)
  title: string;
  @minLength(1)
  @maxLength(32)
  state: string;
  execution_mode: ExecutionMode;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  driver_user_id?: (Uuid | null);
  @maxLength(120)
  driver_name?: (string | null);
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  state_version: int64;
  allowed_actions: PortalAllowedActions;
  host_instance_id?: (Uuid | null);
  @maxLength(256)
  host_hostname?: (string | null);
  worktree_id?: (Uuid | null);
  @maxLength(1024)
  worktree_path?: (string | null);
  @minLength(1)
  @maxLength(32)
  default_agent_profile: string;
  @maxItems(32)
  relay_transfers: PortalRelayTransferSummary[];
  @maxItems(200)
  teammates: PortalTeammate[];
  @maxItems(32)
  owned_instances: PortalOwnedInstance[];
  gdd_stage_subject_oid?: (LooseGitOid | null);
  @maxItems(32)
  active_runs: PortalActiveRun[];
  @maxItems(32)
  pending_approvals: PortalPendingApproval[];
}

@jsonSchema
model PortalRelayInviteReceipt {
  workroom_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  event_seq: int64;
  invited_user_id: Uuid;
  @maxLength(120)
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

@jsonSchema
model PortalInboxView {
  user_id: Uuid;
  @maxItems(500)
  items: unknown[];
  counts: PortalInboxCounts;
}

@jsonSchema
model PortalFleetView {
  team_id: Uuid;
  @maxItems(500)
  instances: unknown[];
  @maxItems(500)
  merge_proposals: unknown[];
  @maxItems(500)
  pending_approvals: unknown[];
  @maxItems(500)
  revisions: unknown[];
  current_bundle?: Record<unknown> | null;
}

@jsonSchema
model PortalArchiveSessionsView {
  mode: (string | null);
  query: (string | null);
  @maxItems(200)
  projects: unknown[];
  @maxItems(200)
  members: unknown[];
  @maxItems(200)
  sessions: unknown[];
  @maxItems(200)
  turn_hits: unknown[];
  has_more: boolean;
  @maxLength(64)
  next_cursor?: (string | null);
  turns_has_more: boolean;
  @maxLength(64)
  turns_next_cursor?: (string | null);
}

@jsonSchema
model PortalSessionTurnsView {
  session: Record<unknown>;
  @maxItems(500)
  turns: unknown[];
  has_older: boolean;
  has_newer: boolean;
  @minValue(0)
  @maxValue(9007199254740991)
  window_start_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  window_end_seq: int64;
}

@jsonSchema
model PortalMemoryNotesView {
  @maxItems(200)
  notes: unknown[];
  has_more: boolean;
  @maxLength(64)
  next_cursor?: (string | null);
}

@jsonSchema
model PortalMemoryNoteRevisionsView {
  note_id: Uuid;
  @maxItems(200)
  revisions: unknown[];
  has_more: boolean;
  @maxLength(64)
  next_cursor?: (string | null);
}
