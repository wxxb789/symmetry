import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model WorkroomJoinResponseTurn {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
}

model WorkroomJoinResponseSnapshotDriverOption1Value {
  user_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  revision: int64;
  execution_mode: "interactive" | "gdd" | "trigger";
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
}

model WorkroomJoinResponseSnapshotWorktreeClaimOption1Value {
  instance_id: Uuid;
  worktree_id: Uuid;
  owner_run_id: Uuid | null;
  active_switch_id: Uuid | null;
  fenced_until_stop_of_run_id: Uuid | null;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

model WorkroomJoinResponseSnapshotContractRevisionOption1Value {
  @minValue(1)
  @maxValue(2147483647)
  revision: int64;
  @maxLength(10000)
  body: string;
}

model WorkroomJoinResponseSnapshotPlanItemValue {
  @minLength(1)
  @maxLength(256)
  item_key: string;
  @maxLength(4096)
  title: string;
  state: "pending" | "in_progress" | "done" | "blocked";
  @minValue(0)
  @maxValue(9007199254740991)
  ordinal: int64;
}

model WorkroomJoinResponseSnapshotGddStageOption1Value {
  @minLength(1)
  @maxLength(64)
  stage: string;
  @minLength(1)
  @maxLength(64)
  state: string;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  subject_commit_oid?: (LooseGitOid | null);
}

model WorkroomJoinResponseSnapshotActiveRunsItemValue {
  run_id: Uuid;
  access_mode: "writer" | "readonly";
  @maxLength(128)
  agent_profile?: (string | null);
  @maxLength(256)
  active_turn_id?: (string | null);
  @minLength(1)
  @maxLength(64)
  state: string;
}

model WorkroomJoinResponseSnapshotPendingApprovalsItemValue {
  approval_id: Uuid;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(64)
  status: string;
  @maxProperties(64)
  payload: unknown;
  requested_at?: (string | null);
}

model WorkroomJoinResponseSnapshotDiffOption1Value {
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
  reported_at?: (string | null);
  @maxLength(8192)
  diff_stat?: string;
  @maxLength(8192)
  patch_preview?: string;
}

model WorkroomJoinResponseSnapshotArtifactsItemValue {
  @minLength(1)
  @maxLength(256)
  artifact_key: string;
  @maxLength(512)
  title: string;
  @minLength(1)
  @maxLength(64)
  kind: string;
  @maxLength(2048)
  uri?: (string | null);
  @pattern("^([0-9a-f]{64}|)$")
  sha256?: (string | null);
}

@extension("dependentRequired", #{
  archive_turn_id: #["archive_session_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_session_id: #["archive_turn_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_incarnation_seq: #["archive_turn_id", "archive_session_id", "archive_turn_seq"],
  archive_turn_seq: #["archive_turn_id", "archive_session_id", "archive_incarnation_seq"],
})
model WorkroomJoinResponseRoomEvent {
  schema_version: "symmetry.v2.room_event";
  workroom_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind: "message" | "held_draft" | "redaction_applied" | "thread_summary" | "plan_updated" | "contract_updated" | "driver_changed" | "relay_state" | "switch_receipt" | "approval_state" | "system_notice";
  thread_id?: Uuid;
  @minLength(1)
  @maxLength(128)
  client_msg_id?: string;
  author_kind: "user" | "agent" | "system";
  author_user_id?: Uuid;
  @minLength(1)
  @maxLength(128)
  author_agent_profile?: string;
  source_run_id?: Uuid;
  @minLength(1)
  @maxLength(256)
  source_turn_id?: string;
  archive_turn_id?: Uuid;
  archive_session_id?: Uuid;
  @minValue(1)
  @maxValue(2147483647)
  archive_incarnation_seq?: int64;
  @minValue(1)
  @maxValue(2147483647)
  archive_turn_seq?: int64;
  is_quarantined?: boolean;
  @maxProperties(64)
  payload: unknown;
  occurred_at: Timestamp;
}

model WorkroomJoinResponseQuarantinedTombstone {
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind: "quarantined_tombstone";
  redacted_event_id: Uuid;
  occurred_at: Timestamp;
}

union WorkroomJoinResponseSnapshotRecentEventsItemUnion {
  option0: WorkroomJoinResponseRoomEvent;
  option1: WorkroomJoinResponseQuarantinedTombstone;
}

model WorkroomJoinResponseSnapshotLatestSwitchOption1Value {
  switch_id: Uuid;
  from_run_id?: (null | Uuid);
  @maxLength(128)
  to_agent_profile?: (string | null);
  state: "pending" | "stop_proven" | "completed" | "aborted" | "superseded";
  fidelity?: Record<unknown> | null;
  @maxLength(4096)
  error?: (string | null);
  updated_at?: (string | null);
}

model WorkroomJoinResponseSnapshot {
  driver: (null | WorkroomJoinResponseSnapshotDriverOption1Value);
  worktree_claim: (null | WorkroomJoinResponseSnapshotWorktreeClaimOption1Value);
  contract_revision: (null | WorkroomJoinResponseSnapshotContractRevisionOption1Value);
  @maxItems(200)
  plan: WorkroomJoinResponseSnapshotPlanItemValue[];
  gdd_stage: (null | WorkroomJoinResponseSnapshotGddStageOption1Value);
  @maxItems(32)
  active_runs?: WorkroomJoinResponseSnapshotActiveRunsItemValue[];
  @maxItems(32)
  pending_approvals?: WorkroomJoinResponseSnapshotPendingApprovalsItemValue[];
  diff?: (null | WorkroomJoinResponseSnapshotDiffOption1Value);
  @maxItems(100)
  artifacts?: WorkroomJoinResponseSnapshotArtifactsItemValue[];
  @maxItems(100)
  recent_events: WorkroomJoinResponseSnapshotRecentEventsItemUnion[];
  @maxItems(100)
  finalized_turns: WorkroomJoinResponseTurn[];
  latest_switch?: (null | WorkroomJoinResponseSnapshotLatestSwitchOption1Value);
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
}

model WorkroomJoinResponseSnapshotEnvelopeValue {
  schema_version: "symmetry.v2.workroom_join";
  mode: "snapshot";
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  cut_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @maxItems(256)
  active_turns: WorkroomJoinResponseTurn[];
  snapshot: WorkroomJoinResponseSnapshot;
}

union WorkroomJoinResponseDeltaEnvelopeValueEventsItemUnion {
  option0: WorkroomJoinResponseRoomEvent;
  option1: WorkroomJoinResponseQuarantinedTombstone;
}

model WorkroomJoinResponseRoomProjectionWorktreeClaimWorktreeClaimValueOption1Value {
  instance_id: Uuid;
  worktree_id: Uuid;
  owner_run_id: Uuid | null;
  active_switch_id: Uuid | null;
  fenced_until_stop_of_run_id: Uuid | null;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

union WorkroomJoinResponseRoomProjectionWorktreeClaimWorktreeClaimValue {
  option0: null;
  option1: WorkroomJoinResponseRoomProjectionWorktreeClaimWorktreeClaimValueOption1Value;
}

model WorkroomJoinResponseRoomProjectionActiveRunsActiveRunsItemValue {
  run_id: Uuid;
  access_mode: "writer" | "readonly";
  @maxLength(128)
  agent_profile?: (string | null);
  @maxLength(256)
  active_turn_id?: (string | null);
  @minLength(1)
  @maxLength(64)
  state: string;
}

model WorkroomJoinResponseRoomProjectionGddStageGddStageValueOption1Value {
  @minLength(1)
  @maxLength(64)
  stage: string;
  @minLength(1)
  @maxLength(64)
  state: string;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  subject_commit_oid?: (LooseGitOid | null);
}

union WorkroomJoinResponseRoomProjectionGddStageGddStageValue {
  option0: null;
  option1: WorkroomJoinResponseRoomProjectionGddStageGddStageValueOption1Value;
}

model WorkroomJoinResponseRoomProjectionPlanPlanItemValue {
  @minLength(1)
  @maxLength(256)
  item_key: string;
  @maxLength(4096)
  title: string;
  state: "pending" | "in_progress" | "done" | "blocked";
  @minValue(0)
  @maxValue(9007199254740991)
  ordinal: int64;
}

model WorkroomJoinResponseRoomProjectionDiffDiffValueOption1Value {
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
  reported_at?: (string | null);
  @maxLength(8192)
  diff_stat?: string;
  @maxLength(8192)
  patch_preview?: string;
}

union WorkroomJoinResponseRoomProjectionDiffDiffValue {
  option0: null;
  option1: WorkroomJoinResponseRoomProjectionDiffDiffValueOption1Value;
}

model WorkroomJoinResponseRoomProjectionPendingApprovalsPendingApprovalsItemValue {
  approval_id: Uuid;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(64)
  status: string;
  @maxProperties(64)
  payload: unknown;
  requested_at?: (string | null);
}

model WorkroomJoinResponseRoomProjectionLatestSwitchLatestSwitchValueOption1Value {
  switch_id: Uuid;
  from_run_id?: (null | Uuid);
  @maxLength(128)
  to_agent_profile?: (string | null);
  state: "pending" | "stop_proven" | "completed" | "aborted" | "superseded";
  fidelity?: Record<unknown> | null;
  @maxLength(4096)
  error?: (string | null);
  updated_at?: (string | null);
}

union WorkroomJoinResponseRoomProjectionLatestSwitchLatestSwitchValue {
  option0: null;
  option1: WorkroomJoinResponseRoomProjectionLatestSwitchLatestSwitchValueOption1Value;
}


model WorkroomJoinResponseRoomProjection {
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version: int64;
  worktree_claim: WorkroomJoinResponseRoomProjectionWorktreeClaimWorktreeClaimValue;
  active_runs: WorkroomJoinResponseRoomProjectionActiveRunsActiveRunsItemValue[];
  gdd_stage: WorkroomJoinResponseRoomProjectionGddStageGddStageValue;
  plan: WorkroomJoinResponseRoomProjectionPlanPlanItemValue[];
  diff?: WorkroomJoinResponseRoomProjectionDiffDiffValue;
  pending_approvals: WorkroomJoinResponseRoomProjectionPendingApprovalsPendingApprovalsItemValue[];
  latest_switch?: WorkroomJoinResponseRoomProjectionLatestSwitchLatestSwitchValue;
}

model WorkroomJoinResponseDeltaEnvelopeValue {
  schema_version: "symmetry.v2.workroom_join";
  mode: "delta";
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  cut_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @maxItems(256)
  active_turns: WorkroomJoinResponseTurn[];
  @maxItems(500)
  events: WorkroomJoinResponseDeltaEnvelopeValueEventsItemUnion[];
  "projection"?: WorkroomJoinResponseRoomProjection;
}

@jsonSchema
union WorkroomJoinResponse {
  option0: WorkroomJoinResponseSnapshotEnvelopeValue;
  option1: WorkroomJoinResponseDeltaEnvelopeValue;
}
model WorkroomJoinResponseBase {
  schema_version: "symmetry.v2.workroom_join";
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  cut_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @maxItems(256)
  active_turns: WorkroomJoinResponseTurn[];
}
