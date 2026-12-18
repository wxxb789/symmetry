import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- shared room models

model RoomPlanItem {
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

model RoomDriverProjection {
  user_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  revision: int64;
  execution_mode: ExecutionMode;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
}

model RoomWorktreeClaimProjection {
  instance_id: Uuid;
  worktree_id: Uuid;
  owner_run_id: Uuid | null;
  active_switch_id: Uuid | null;
  fenced_until_stop_of_run_id: Uuid | null;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

model RoomContractRevisionProjection {
  @minValue(1)
  @maxValue(2147483647)
  revision: int64;
  @maxLength(10000)
  body: string;
}

model RoomGddStageProjection {
  @minLength(1)
  @maxLength(64)
  stage: string;
  @minLength(1)
  @maxLength(64)
  state: string;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  subject_commit_oid?: LooseGitOid | null;
}

model RoomActiveRunProjection {
  run_id: Uuid;
  access_mode: "writer" | "readonly";
  @maxLength(128)
  agent_profile?: string | null;
  @maxLength(256)
  active_turn_id?: string | null;
  @minLength(1)
  @maxLength(64)
  state: string;
}

model RoomActiveTurn {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
}

model RoomArtifactProjection {
  @minLength(1)
  @maxLength(256)
  artifact_key: string;
  @maxLength(512)
  title: string;
  @minLength(1)
  @maxLength(64)
  kind: string;
  @maxLength(2048)
  uri?: string | null;
  @pattern("^([0-9a-f]{64}|)$")
  sha256?: string | null;
}

model RoomDiffProjection {
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
  run_id?: Uuid | null;
  reported_at?: Timestamp | null;
  @maxLength(8192)
  diff_stat?: string;
  @maxLength(8192)
  patch_preview?: string;
}

model SwitchStopProof {
  wait_stopped: true;
  os_mechanism: "windows_job_object" | "linux_process_group" | "systemd_scope";
  @minLength(1)
  @maxLength(128)
  launch_id?: string | null;
  @minLength(1)
  @maxLength(128)
  receipt_id?: string | null;
  @minLength(1)
  @maxLength(256)
  owner_session_id?: string | null;
  claim_id?: Uuid | null;
  @minValue(1)
  @maxValue(9007199254740991)
  generation?: int64 | null;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch?: int64 | null;
}

model SwitchFidelityLosses {
  @minValue(0)
  @maxValue(2147483647)
  encrypted_thinking_stripped: int64;
  @minValue(0)
  @maxValue(2147483647)
  role_flattened: int64;
  @minValue(0)
  @maxValue(2147483647)
  aborted_partial_tool: int64;
  @minValue(0)
  @maxValue(2147483647)
  truncated_tool_output: int64;
  @minValue(0)
  @maxValue(2147483647)
  fallback_constructed_context: int64;
}

model SwitchFidelity {
  converted: boolean;
  installed: boolean;
  loaded: boolean;
  resumed: boolean | null;
  @minLength(1)
  @maxLength(256)
  seeded_target_session_id: string | null;
  losses: SwitchFidelityLosses;
  resumed_run_id?: Uuid;
  @minLength(1)
  @maxLength(256)
  resumed_turn_id?: string;
  @minLength(1)
  @maxLength(256)
  observed_native_session_id?: string;
}

model RoomLatestSwitchProjection {
  switch_id: Uuid;
  from_run_id?: Uuid | null;
  @maxLength(128)
  to_agent_profile?: string | null;
  state: "pending" | "stop_proven" | "completed" | "aborted" | "superseded";
  fidelity?: SwitchFidelity | null;
  @maxLength(4096)
  error?: string | null;
  updated_at?: Timestamp | null;
}

model ApprovalPayload {
  @maxLength(128)
  tool_name?: string;
  @maxLength(128)
  tool?: string;
  @maxLength(512)
  command?: string;
  @maxLength(512)
  summary?: string;
}

model RoomPendingApprovalProjection {
  approval_id: Uuid;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(64)
  status: string;
  payload: ApprovalPayload;
  requested_at?: Timestamp | null;
}

model RoomProjection {
  state_version: int64;
  driver: RoomDriverProjection | null;
  worktree_claim: RoomWorktreeClaimProjection | null;
  active_runs: RoomActiveRunProjection[];
  gdd_stage: RoomGddStageProjection | null;
  plan: RoomPlanItem[];
  diff: RoomDiffProjection | null;
  pending_approvals: RoomPendingApprovalProjection[];
  latest_switch: RoomLatestSwitchProjection | null;
}

@jsonSchema
model RoomStateUpdated {
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  state_version: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  driver: RoomDriverProjection | null;
  worktree_claim: RoomWorktreeClaimProjection | null;
  @maxItems(32)
  active_runs: RoomActiveRunProjection[];
  @maxItems(256)
  active_turns: RoomActiveTurn[];
  gdd_stage: RoomGddStageProjection | null;
  @maxItems(200)
  plan: RoomPlanItem[];
  diff: RoomDiffProjection | null;
  @maxItems(32)
  pending_approvals: RoomPendingApprovalProjection[];
  latest_switch: RoomLatestSwitchProjection | null;
}

// ---------------------------------------------------------------- room events

model RoomEventCommon {
  schema_version: "symmetry.v2.room_event";
  workroom_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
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
  occurred_at: Timestamp;
}

model RoomEventMessagePayload {
  @minLength(1)
  @maxLength(65536)
  body: string;
  @maxItems(64)
  mentions?: string[];
  dispositions?: Record<"wake" | "steer">;
  origin?: "human" | "automation";
  @maxItems(256)
  notified_user_ids?: Uuid[];
  mode?: "writer" | "readonly";
}

model RoomEventHeldDraftPayload {
  @minLength(1)
  @maxLength(65536)
  body: string;
  @minValue(0)
  @maxValue(9007199254740991)
  observed_room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
}

model RoomEventRedactionAppliedPayload {
  target_event_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  target_seq: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @maxLength(512)
  reason?: string | null;
}

model RoomEventThreadSummaryPayload {
  thread_id: Uuid;
  @minLength(1)
  @maxLength(65536)
  body: string;
}

model RoomEventPlanUpdatedPayload {
  @maxItems(200)
  items: RoomPlanItem[];
  @minLength(1)
  @maxLength(256)
  updated_item_key: string;
  state: "pending" | "in_progress" | "done" | "blocked";
}

model RoomEventContractUpdatedPayload {
  @minValue(1)
  @maxValue(2147483647)
  revision?: int64;
  @maxLength(10000)
  body?: string;
  @maxLength(4096)
  summary?: string;
}

model RoomEventDriverChangedPayload {
  previous_driver_user_id: Uuid | null;
  driver_user_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  mode_generation: int64;
  execution_mode?: ExecutionMode;
  @maxLength(256)
  base_branch?: string;
  @minLength(1)
  @maxLength(128)
  reason: string;
}

model RoomEventRelayStatePayload {
  relay_kind: "snapshot_transfer" | "agent_switch" | "in_place_invite";
  state: "consented" | "transferred" | "stopping" | "invited" | "staged" | "reserved" | "reconciled" | "completed" | "aborted";
  transfer_id?: Uuid;
  candidate_oid?: LooseGitOid;
  file_manifest_sha256?: Sha256Hex;
  source_instance_id?: Uuid;
  target_instance_id?: Uuid;
  target_worktree_id?: Uuid;
  switch_id?: Uuid;
  from_run_id?: Uuid;
  @minLength(1)
  @maxLength(128)
  to_agent_profile?: string;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq_cut?: int64;
  relayed_from_user_id?: Uuid;
  invited_user_id?: Uuid;
  @maxLength(200)
  invited_display_name?: string;
  @maxLength(65536)
  body?: string;
}

model RoomEventSwitchReceiptPayload {
  switch_id: Uuid;
  worktree_id: Uuid;
  from_run_id: Uuid;
  @minLength(1)
  @maxLength(128)
  to_agent_profile: string;
  stop_proof: SwitchStopProof;
  fidelity: SwitchFidelity;
  resumed_run_id?: Uuid;
  @minLength(1)
  @maxLength(256)
  resumed_turn_id?: string;
  @minLength(1)
  @maxLength(256)
  observed_native_session_id?: string;
}

model RoomEventApprovalStatePayload {
  approval_request_id: Uuid;
  status: "pending" | "approved" | "rejected" | "expired";
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @maxLength(128)
  tool_name?: string;
  @maxLength(128)
  tool?: string;
  @maxLength(512)
  command?: string;
  @maxLength(512)
  summary?: string;
  command_id?: Uuid;
}

model RoomEventSystemNoticePayload {
  notice?:
    | "promoted_to_task"
    | "writer_no_reply_mutation_receipt"
    | "readonly_no_reply_unverified_evidence"
    | "agent_hop_budget_exhausted"
    | "agent_switch_aborted"
    | "gdd_stage_enqueued";
  task_id?: Uuid;
  @minValue(0)
  @maxValue(2147483647)
  contract_revision?: int64;
  @maxLength(128)
  agent_profile?: string;
  @minValue(0)
  @maxValue(1000000)
  mutated_files?: int64;
  head_changed?: boolean;
  @maxItems(128)
  mutating_tools?: string[];
  evidence_verified?: boolean;
  @maxLength(65536)
  body?: string;
  @maxLength(64)
  failure_outcome?: string;
  @maxItems(64)
  skipped_targets?: string[];
  switch_id?: Uuid;
  @maxLength(128)
  to_agent_profile?: string;
  @maxLength(4096)
  error?: string | null;
  @maxLength(64)
  stage?: string;
  @maxLength(64)
  previous_stage?: string;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation?: int64;
  subject_commit_oid?: GitOid;
  @maxLength(256)
  base_branch?: string;
  @maxLength(128)
  request_id?: string;
  untrusted?: boolean;
  @maxLength(64)
  state?: string;
}

model RoomEventMessage {
  ...RoomEventCommon;
  kind: "message";
  payload: RoomEventMessagePayload;
}

model RoomEventHeldDraft {
  ...RoomEventCommon;
  kind: "held_draft";
  payload: RoomEventHeldDraftPayload;
}

model RoomEventRedactionApplied {
  ...RoomEventCommon;
  kind: "redaction_applied";
  payload: RoomEventRedactionAppliedPayload;
}

model RoomEventThreadSummary {
  ...RoomEventCommon;
  kind: "thread_summary";
  payload: RoomEventThreadSummaryPayload;
}

model RoomEventPlanUpdated {
  ...RoomEventCommon;
  kind: "plan_updated";
  payload: RoomEventPlanUpdatedPayload;
}

model RoomEventContractUpdated {
  ...RoomEventCommon;
  kind: "contract_updated";
  payload: RoomEventContractUpdatedPayload;
}

model RoomEventDriverChanged {
  ...RoomEventCommon;
  kind: "driver_changed";
  payload: RoomEventDriverChangedPayload;
}

model RoomEventRelayState {
  ...RoomEventCommon;
  kind: "relay_state";
  payload: RoomEventRelayStatePayload;
}

model RoomEventSwitchReceipt {
  ...RoomEventCommon;
  kind: "switch_receipt";
  payload: RoomEventSwitchReceiptPayload;
}

model RoomEventApprovalState {
  ...RoomEventCommon;
  kind: "approval_state";
  payload: RoomEventApprovalStatePayload;
}

model RoomEventSystemNotice {
  ...RoomEventCommon;
  kind: "system_notice";
  payload: RoomEventSystemNoticePayload;
}

@jsonSchema
@extension("dependentRequired", #{
  archive_turn_id: #["archive_session_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_session_id: #["archive_turn_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_incarnation_seq: #["archive_turn_id", "archive_session_id", "archive_turn_seq"],
  archive_turn_seq: #["archive_turn_id", "archive_session_id", "archive_incarnation_seq"],
})
union RoomEvent {
  message: RoomEventMessage,
  held_draft: RoomEventHeldDraft,
  redaction_applied: RoomEventRedactionApplied,
  thread_summary: RoomEventThreadSummary,
  plan_updated: RoomEventPlanUpdated,
  contract_updated: RoomEventContractUpdated,
  driver_changed: RoomEventDriverChanged,
  relay_state: RoomEventRelayState,
  switch_receipt: RoomEventSwitchReceipt,
  approval_state: RoomEventApprovalState,
  system_notice: RoomEventSystemNotice,
}

model QuarantinedTombstone {
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind: "quarantined_tombstone";
  redacted_event_id: Uuid;
  occurred_at: Timestamp;
}

@jsonSchema
union RoomEventFramePayload {
  room_event: RoomEvent,
  quarantined_tombstone: QuarantinedTombstone,
}

model RoomSequencedEventItem {
  ...QuarantinedTombstone;
}

// ---------------------------------------------------------------- run commands

model RunCommandSteerPayload {
  @minLength(1)
  @maxLength(32768)
  body: string;
  @minLength(1)
  @maxLength(128)
  target_agent_profile: string;
  @minLength(1)
  @maxLength(256)
  target_turn_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  source_event_seq: int64;
  relayed_by_user_id: Uuid;
}

model RunCommandAbortPayload {
  @minLength(1)
  @maxLength(256)
  reason: string;
  switch_id?: Uuid;
}

model RunCommandApproveToolPayload {
  approval_request_id: Uuid;
  decision: "approved" | "rejected";
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  resolved_by_user_id: Uuid;
}

model RunCommandSteer {
  schema_version: "symmetry.v2.run_command";
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "steer";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  payload: RunCommandSteerPayload;
}

model RunCommandAbort {
  schema_version: "symmetry.v2.run_command";
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "abort";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  payload: RunCommandAbortPayload;
}

model RunCommandApproveTool {
  schema_version: "symmetry.v2.run_command";
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "approve_tool";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  payload: RunCommandApproveToolPayload;
}

@jsonSchema
union RunCommand {
  steer: RunCommandSteer,
  abort: RunCommandAbort,
  approve_tool: RunCommandApproveTool,
}

model RunCommandFrameSteer {
  schema_version?: "symmetry.v2.run_command";
  id: Uuid;
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "steer";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  payload: RunCommandSteerPayload;
}

model RunCommandFrameAbort {
  schema_version?: "symmetry.v2.run_command";
  id: Uuid;
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "abort";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  payload: RunCommandAbortPayload;
}

model RunCommandFrameApproveTool {
  schema_version?: "symmetry.v2.run_command";
  id: Uuid;
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "approve_tool";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  payload: RunCommandApproveToolPayload;
}

@jsonSchema
union RunCommandFramePayload {
  steer: RunCommandFrameSteer,
  abort: RunCommandFrameAbort,
  approve_tool: RunCommandFrameApproveTool,
}

// ---------------------------------------------------------------- live frames

model RoomEventFrame {
  event: "room:event";
  payload: RoomEventFramePayload;
}

model RunCommandFrame {
  event: "run:command";
  payload: RunCommandFramePayload;
}

model RunTokenDeltaFrame {
  event: "run:token_delta";
  payload: RunTokenDelta;
}

model RunTurnStartedFrame {
  event: "run:turn_started";
  payload: RunTurnStartedBroadcast;
}

model RunTurnEndedFrame {
  event: "run:turn_ended";
  payload: RunTurnEnded;
}

model RoomStateUpdatedFrame {
  event: "room:state_updated";
  payload: RoomStateUpdated;
}

@jsonSchema
model RunTokenDelta {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  chunk_seq: int64;
  @maxLength(65536)
  text: string;
  tentative?: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  producer_incarnation?: int64;
  reset?: boolean;
  invalidated?: boolean;
}

@jsonSchema
model RunTurnStartedBroadcast {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  state_version: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
}

@jsonSchema
model RunTurnEnded {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  outcome: "completed" | "no_reply" | "aborted" | "failed";
}

@jsonSchema
model RunCommandAck {
  ...RunFenceFields;
  run_id: Uuid;
  command_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  outcome?: "applied" | "rejected" | "unknown";
  @minLength(1)
  @maxLength(256)
  turn_id?: string;
}
