import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model InstanceRevokeRequest {
  @maxLength(512)
  reason?: string;
}

@jsonSchema
model PosterAuthorizationRequest {
  provider: "github" | "azure_devops";
  @minLength(1)
  @maxLength(256)
  actor: string;
}

@jsonSchema
model VcsCustodyAttestationRequest {
  provider: "github" | "azure_devops";
  @minLength(1)
  @maxLength(256)
  principal: string;
  @minLength(1)
  @maxLength(256)
  credential_fingerprint: string;
  isolated_vcs_provider: "github" | "azure_devops" | null;
  @maxLength(256)
  isolated_vcs_principal?: string | null;
  @maxLength(256)
  isolated_vcs_credential_fingerprint?: string | null;
  isolated_vcs_custody_verified?: boolean;
}

@jsonSchema
model CreateTaskRequest {
  @minLength(1)
  @maxLength(512)
  title: string;
  @minLength(1)
  @maxLength(64)
  default_agent_profile?: string;
  @maxLength(8000)
  contract?: string;
  project_id?: Uuid;
}

@jsonSchema
model UpdateTaskStateRequest {
  state: "open" | "in_progress" | "in_review" | "blocked" | "done" | "archived";
  @minValue(0)
  @maxValue(9007199254740991)
  expected_lock_version?: int64;
}

@jsonSchema
model PinMemoryNoteRequest {
  pinned: boolean;
  @minValue(0)
  @maxValue(9007199254740991)
  expected_lock_version?: int64;
}

@jsonSchema
model RelayInviteRequest {
  target_user_id: Uuid;
  @maxLength(1000)
  note?: string;
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}

@jsonSchema
model GddFreezeSubjectRequest {
  subject_commit_oid: GitOid;
}

@jsonSchema
model PrReviewAdmitRequest {
  @maxLength(128)
  attempt_id?: string;
}

@jsonSchema
model ArchiveMutationRequest {
  @maxLength(512)
  reason?: string;
  @maxLength(32768)
  body?: string;
  @minValue(0)
  @maxValue(9007199254740991)
  expected_lock_version?: int64;
  @maxLength(512)
  title?: string;
  @maxLength(4096)
  summary_line?: string;
  @maxLength(65536)
  body_markdown?: string;
  base_revision_id?: Uuid;
  by_note_id?: Uuid;
  expected_disposition?: "proposed" | "approved" | "rejected" | "superseded";
}

@jsonSchema
model ArchiveDreamRequest {
  @maxLength(512)
  reason?: string;
}

@jsonSchema
model WorkroomJoinRequest {
  protocol_version?: ProtocolVersion;
  @minValue(0)
  @maxValue(9007199254740991)
  after_seq?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version?: int64;
}

@jsonSchema
model FleetJoinReply {
  team_id: Uuid;
  @maxProperties(1024)
  presence_state: unknown;
}

@jsonSchema
model WorkroomAdmitRequest {
  @maxLength(128)
  request_id?: string;
  @minLength(1)
  @maxLength(128)
  target_agent_profile?: string;
  @minLength(1)
  @maxLength(256)
  launch_id?: string;
  @minLength(1)
  @maxLength(256)
  receipt_id?: string;
}

@jsonSchema
model StartTurnRequest {
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  steer_mode?: "native_mid_turn" | "next_turn" | "unsupported";
  @minValue(0)
  @maxValue(9007199254740991)
  seed_room_seq?: int64;
  @maxProperties(64)
  seed_receipt?: unknown;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  dispatch_only?: boolean;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
}

@jsonSchema
model SteerAppliedRequest {
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
}

@jsonSchema
model SteerUnappliedRequest {
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  status: "held" | "rejected" | "superseded" | "aborted";
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
}

@jsonSchema
model RoomMessageRequest {
  workroom_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(32768)
  body: string;
  silence_intent?: boolean;
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  thread_id?: Uuid;
  @minValue(0)
  @maxValue(1000000)
  mutated_files?: int64;
  @maxItems(256)
  mutated_paths?: string[];
  head?: LooseGitOid;
  before_head?: LooseGitOid;
  after_head?: LooseGitOid;
  before_status_sha256?: Sha256Hex;
  after_status_sha256?: Sha256Hex;
  before_content_sha256?: Sha256Hex;
  after_content_sha256?: Sha256Hex;
  @maxItems(128)
  mutating_tools?: string[];
  mutation_evidence_status?: string;
  @minLength(1)
  @maxLength(256)
  observed_native_session_id?: string;
  @maxLength(1024)
  workspace_display?: string;
}

@jsonSchema
model RoomHeldDraftRequest {
  workroom_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(32768)
  body: string;
  @minValue(0)
  @maxValue(9007199254740991)
  observed_room_seq?: int64;
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  @minLength(1)
  @maxLength(256)
  observed_native_session_id?: string;
  @maxLength(1024)
  workspace_display?: string;
}

@jsonSchema
model ApprovalRequest {
  workroom_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(256)
  approval_id: string;
  @maxProperties(64)
  payload: unknown;
}

@jsonSchema
model DriverCommand {
  task_id?: Uuid;
  expected_driver_user_id?: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  expected_driver_revision: int64;
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}

@jsonSchema
model PauseTakeoverRequest {
  task_id?: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  expected_driver_revision: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  expected_mode_generation: int64;
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}

@jsonSchema
model SwitchAgentRequest {
  task_id?: Uuid;
  from_run_id: Uuid;
  @minLength(1)
  @maxLength(128)
  to_agent_profile: string;
  @minValue(1)
  @maxValue(9007199254740991)
  expected_driver_revision: int64;
  @minLength(1)
  @maxLength(256)
  source_session_id?: string;
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}

@jsonSchema
model GddHumanGrantRequest {
  @minLength(1)
  @maxLength(64)
  action: string;
  @maxProperties(256)
  context?: unknown;
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}

@jsonSchema
model ArtifactPinRequest {
  @minLength(1)
  @maxLength(256)
  artifact_key: string;
  @minLength(1)
  @maxLength(512)
  title: string;
  @minLength(1)
  @maxLength(64)
  kind?: string;
  @maxLength(2048)
  uri?: string | null;
  @pattern("^([0-9a-f]{64}|)$")
  sha256?: string | null;
  @maxProperties(64)
  metadata?: unknown;
}

@jsonSchema
model ThreadSummarizeRequest {
  @minLength(1)
  @maxLength(32768)
  summary?: string;
  @minLength(1)
  @maxLength(32768)
  body?: string;
}

@jsonSchema
model SwitchResumedRequest {
  resumed: boolean;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(256)
  native_session_id: string;
}

@jsonSchema
model RelayStageRequest {
  candidate_oid: GitOid;
  file_manifest_sha256: Sha256Hex;
  target_instance_id: Uuid;
  @maxProperties(1024)
  manifest?: unknown;
  @maxItems(512)
  excluded_paths?: string[];
  @minValue(1)
  @maxValue(9007199254740991)
  ttl_seconds?: int64;
}

@jsonSchema
model RelayConsentRequest {
  candidate_oid: GitOid;
  file_manifest_sha256: Sha256Hex;
  target_instance_id: Uuid;
}

@jsonSchema
model RelayReserveRequest {
  target_worktree_id: Uuid;
}

@jsonSchema
model RelayReconcileRequest {
  rollback_completed?: boolean;
}

@jsonSchema
model RelayCompleteRequest {
  verified_candidate_oid: GitOid;
  target_worktree_id: Uuid;
  verified_manifest_sha256: Sha256Hex;
}

@jsonSchema
model DiffProjectionRequest {
  run_id: Uuid;
  worktree_id?: Uuid;
  @minLength(1)
  @maxLength(256)
  local_worktree_id: string;
  @minLength(1)
  @maxLength(256)
  physical_worktree_id?: string;
  @minLength(1)
  @maxLength(256)
  launch_id: string;
  @minLength(1)
  @maxLength(256)
  receipt_id: string;
  head?: LooseGitOid;
  @maxLength(256)
  branch?: string;
  dirty?: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths?: int64;
  @maxLength(8192)
  diff_stat?: string;
  @maxLength(8192)
  patch_preview?: string;
}

@jsonSchema
model RedactEventRequest {
  @minValue(1)
  @maxValue(9007199254740991)
  seq?: int64;
  @maxLength(512)
  reason?: string;
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}

@jsonSchema
model RoomGetSwitchRequest {
  @minLength(1)
  @maxLength(128)
  switch_id: string;
}

@jsonSchema
model PostMessageRequest {
  @minLength(1)
  @maxLength(32768)
  body: string;
  @minLength(1)
  @maxLength(128)
  client_msg_id: string;
  thread_id?: Uuid;
  @maxItems(16)
  readonly_targets?: string[];
}

@jsonSchema
model ApproveToolRequest {
  approval_request_id: Uuid;
  decision: "approved" | "rejected";
  @minLength(1)
  @maxLength(128)
  client_command_id: string;
}

@jsonSchema
model UpdatePlanItemRequest {
  @minLength(1)
  @maxLength(256)
  item_key: string;
  state: "pending" | "in_progress" | "done" | "blocked";
  @minLength(1)
  @maxLength(128)
  client_command_id: string;
}

@jsonSchema
model RunChunk {
  run_id: Uuid;
  @maxLength(128)
  producer_id?: string;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(1)
  @maxValue(9223372036854775807)
  chunk_seq: int64;
  @minLength(1)
  @maxLength(1048576)
  text: string;
}

@jsonSchema
model RunCommandAck {
  run_id: Uuid;
  command_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  outcome?: "applied" | "rejected" | "unknown" | "unapplied" | "superseded" | "lost";
  turn_id?: string;
  @minLength(1)
  @maxLength(256)
  applied_in_turn_id?: string;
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
model RunTurnStarted {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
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
model RoomDiffUpdated {
  task_id: Uuid;
  workroom_id: Uuid;
  worktree_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
  diff: RoomDiffProjection;
}

@jsonSchema
model RoomDiffProjection {
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
  @maxLength(64)
  reported_at?: string | null;
  @maxLength(8192)
  diff_stat?: string;
  @maxLength(8192)
  patch_preview?: string;
}

@jsonSchema
model RoomStateUpdated {
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  cut_seq?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
  @maxProperties(256)
  worktree_claim?: Record<unknown> | null;
  @maxItems(32)
  active_runs?: unknown[];
  @maxItems(256)
  active_turns?: unknown[];
  @maxProperties(256)
  gdd_stage?: Record<unknown> | null;
  @maxItems(200)
  plan?: unknown[];
  @maxProperties(256)
  diff?: Record<unknown> | null;
  @maxItems(32)
  pending_approvals?: unknown[];
  @maxProperties(256)
  latest_switch?: Record<unknown> | null;
}

@jsonSchema
model RunCommandFramePayload {
  schema_version?: "symmetry.v2.run_command";
  id: Uuid;
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "steer" | "abort" | "approve_tool";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64 | null;
  @maxProperties(64)
  payload: unknown;
}

@jsonSchema
model FleetPresenceEntry {
  @maxLength(256)
  key: string;
  @maxProperties(64)
  metas: unknown;
}

@jsonSchema
model FleetPresenceState {
  @maxProperties(1024)
  presences: unknown;
}

@jsonSchema
model FleetPresenceDiff {
  @maxProperties(1024)
  joins: unknown;
  @maxProperties(1024)
  leaves: unknown;
}

@jsonSchema
model SessionCheckinRequest {
  @maxLength(256)
  note?: string;
}
