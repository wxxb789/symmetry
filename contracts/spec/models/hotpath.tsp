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
  ...RunFenceFields;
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
  protocol_version: ProtocolVersion;
  @minValue(0)
  @maxValue(9007199254740991)
  after_seq?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version?: int64;
}

@jsonSchema
model WorkroomPullCommandsRequest {}

@jsonSchema
model WorkroomPullEventsRequest {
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
  claim_id: Uuid;
  @maxLength(128)
  request_id?: string;
  @minLength(1)
  @maxLength(128)
  target_agent_profile?: string;
  local_worktree_id?: Sha256Hex;
}

@jsonSchema
model StartTurnRequest {
  ...RunFenceFields;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  steer_mode?: "native_mid_turn" | "next_turn" | "unsupported";
  @minValue(0)
  @maxValue(9007199254740991)
  seed_room_seq?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
}

@jsonSchema
model RunProgressRequest {
  ...RunFenceFields;
  @minValue(0)
  @maxValue(9007199254740991)
  observed_room_seq: int64;
}

@jsonSchema
model SteerAppliedRequest {
  ...RunFenceFields;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq: int64;
}

@jsonSchema
model SteerUnappliedRequest {
  ...RunFenceFields;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  status: SteerOutcome.not_applied_proven | SteerOutcome.unknown_outcome;
}

@jsonSchema
model RoomMessageRequest {
  ...RunFenceFields;
  workroom_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(32768)
  body: string;
  silence_intent?: boolean;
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
  ...RunFenceFields;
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
  @minLength(1)
  @maxLength(256)
  observed_native_session_id?: string;
  @maxLength(1024)
  workspace_display?: string;
}

@jsonSchema
model ApprovalRequest {
  ...RunFenceFields;
  workroom_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minLength(1)
  @maxLength(256)
  approval_id: string;
  payload: ApprovalPayload;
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
model BindWorktreeRequest {
  instance_id: Uuid;
  local_worktree_id: Sha256Hex;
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
  @minLength(8)
  @maxLength(255)
  action_key: string;
  provider: "github" | "azure_devops";
  @minLength(1)
  @maxLength(255)
  destination_repo: string;
  @minLength(1)
  @maxLength(255)
  target_branch: string;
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

model RelayManifestEntry {
  @minLength(1)
  @maxLength(4096)
  path: string;
  mode: "100644" | "100755";
  blob_oid: GitOid;
  @minValue(0)
  @maxValue(9007199254740991)
  size: int64;
}

/** The immutable blob list of a staged snapshot-relay candidate. */
model RelayManifest {
  @maxItems(20000)
  entries: RelayManifestEntry[];
  @minValue(0)
  @maxValue(9007199254740991)
  total_bytes: int64;
}

@jsonSchema
model RelayStageRequest {
  candidate_oid: GitOid;
  file_manifest_sha256: Sha256Hex;
  target_instance_id: Uuid;
  manifest: RelayManifest;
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
  ...RunFenceFields;
  run_id: Uuid;
  worktree_id?: Uuid;
  local_worktree_id: Sha256Hex;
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
  ...RunFenceFields;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  chunk_seq: int64;
  @minLength(1)
  @maxLength(65536)
  text: string;
}

@jsonSchema
model FleetPresenceEntry {
  @maxLength(256)
  key: string;
  @maxProperties(64)
  metas: unknown;
}

@jsonSchema
model FleetPresenceMeta {
  @maxItems(64)
  metas: Record<unknown>[];
}

@jsonSchema
model FleetPresenceState is Record<FleetPresenceMeta>;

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
