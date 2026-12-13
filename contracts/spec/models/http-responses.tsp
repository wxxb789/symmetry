import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// Closed response bodies for every HTTP operation whose payload is not already modelled by a
// legacy DTO. Each model mirrors exactly what the Elixir control plane writes onto the wire, so
// `SymmetryControlWeb.Protocol.json/3` can assert every `:test` response against its operation.

// ---------------------------------------------------------------- health

@jsonSchema
model HealthStatus {
  status: "ok" | "ready" | "unavailable";
  @minLength(1)
  @maxLength(64)
  version: string;
}

// ---------------------------------------------------------------- webhooks

@jsonSchema
model WebhookAck {
  @minLength(1)
  @maxLength(256)
  delivery_id: string;
  @maxLength(256)
  request_id?: (string | null);
  @minLength(1)
  @maxLength(64)
  provider?: string;
  status: "accepted" | "duplicate" | "ignored";
  duplicate?: boolean;
}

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
  execution_mode: "co_working" | "gdd_auto" | "pr_review_auto";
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
  execution_mode: "co_working" | "gdd_auto" | "pr_review_auto";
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
  execution_mode: "co_working" | "gdd_auto" | "pr_review_auto";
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
model PortalOwnedInstance {
  instance_id: Uuid;
  @maxLength(256)
  hostname?: (string | null);
  @maxLength(64)
  os?: (string | null);
  @maxLength(64)
  arch?: (string | null);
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
  execution_mode: "co_working" | "gdd_auto" | "pr_review_auto";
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

// ---------------------------------------------------------------- archive

@jsonSchema
model ArchiveMemoryNoteRevisionView {
  note_id: Uuid;
  revision_id: Uuid;
  @minValue(0)
  @maxValue(2147483647)
  revision?: int64;
  disposition?: ("approved" | "rejected");
  @minLength(1)
  @maxLength(32)
  state?: string;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

@jsonSchema
model ArchiveSupersedeNoteView {
  note_id: Uuid;
  superseded_by_note_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

@jsonSchema
model ArchiveMemoryNoteList {
  @maxItems(200)
  notes: ArchiveMemoryNoteSummary[];
}

@jsonSchema
model ArchiveMemoryNoteSummary {
  note_id: Uuid;
  @maxLength(256)
  slug: (string | null);
  @minLength(1)
  @maxLength(64)
  state: string;
  @maxLength(64)
  category: (string | null);
  revision_id: Uuid;
  @minLength(1)
  @maxLength(32)
  disposition: string;
  @maxLength(512)
  title: (string | null);
  @maxLength(4096)
  summary_line: (string | null);
}

@jsonSchema
model ArchiveQuarantineReceipt {
  @maxItems(500)
  affected_sessions: unknown[];
  @maxItems(500)
  flagged_credential_ids: unknown[];
  @minValue(0)
  @maxValue(9007199254740991)
  quarantined_turns: int64;
  @maxItems(500)
  redacted_revisions: unknown[];
  @minValue(0)
  @maxValue(9007199254740991)
  revoked_lease_count: int64;
  rotation_flagged: boolean;
  @maxItems(500)
  turn_ids: unknown[];
}

@jsonSchema
model ArchiveSearchReceipt {
  scope: string;
  truncated: boolean;
  @maxLength(64)
  next_cursor?: (string | null);
  @maxItems(500)
  turns: unknown[];
}

@jsonSchema
model ArchiveDreamReceipt {
  job_id: (string | int64);
  project_id: Uuid;
}

// ---------------------------------------------------------------- instances

@jsonSchema
model InstancePosterAuthorizationView {
  instance_id: Uuid;
  dedicated_poster: boolean;
  @maxLength(64)
  poster_provider?: (string | null);
  @maxLength(256)
  poster_actor?: (string | null);
}

@jsonSchema
model InstanceVcsCustodyView {
  instance_id: Uuid;
  isolated_vcs_custody_verified: boolean;
  @maxLength(64)
  isolated_vcs_provider?: (string | null);
  @maxLength(256)
  isolated_vcs_principal?: (string | null);
  @pattern("^([0-9a-f]{64}|)$")
  isolated_vcs_credential_fingerprint?: (string | null);
}

// ---------------------------------------------------------------- GDD

@jsonSchema
model GddStageIntentView {
  id: string;
  schema_version: "symmetry.v2.gdd_stage_intent";
  task_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  stage: "implement" | "simplify" | "review" | "gates" | "publish";
  subject_commit_oid: GitOid;
  @minValue(1)
  @maxValue(2147483647)
  contract_rev: int64;
  @pattern("^[0-9a-f]{64}$")
  check_policy_sha256: string;
  bundle_revision_id: Uuid;
  admitted_instance_id?: (Uuid | null);
  admitted_run_id?: (Uuid | null);
  @minLength(1)
  @maxLength(256)
  action_key: string;
  destination?: Record<unknown> | null;
  human_grant?: Record<unknown> | null;
  isolated_vcs_custody_verified?: boolean;
  @maxLength(64)
  isolated_vcs_provider?: (string | null);
  @maxLength(256)
  isolated_vcs_principal?: (string | null);
  @pattern("^([0-9a-f]{64}|)$")
  isolated_vcs_credential_fingerprint?: (string | null);
  @minLength(1)
  @maxLength(64)
  state: string;
  remote_receipt?: Record<unknown> | null;
}

@jsonSchema
model GddCreatedIntentView is GddStageIntentView {
  outcome: "created" | "replayed";
}

@jsonSchema
model GddAdmittedIntentView is GddStageIntentView {
  admission_disposition: "fresh" | "replay_readback_only";
}

@jsonSchema
model GddReconciledIntentView is GddStageIntentView {
  outcome: "created" | "replayed" | "accepted";
}

@jsonSchema
model GddPendingIntentsView {
  @maxItems(200)
  intents: GddStageIntentView[];
}

@jsonSchema
model GddFreezeSubjectView {
  run_id: Uuid;
  subject_commit_oid: GitOid;
}

@jsonSchema
model GddStageRequestView {
  execution_request_id: Uuid;
  workroom_id?: (Uuid | null);
  task_id?: (Uuid | null);
  @maxLength(64)
  kind?: (string | null);
  @maxLength(32)
  stage?: (string | null);
  @maxLength(32)
  access_mode?: (string | null);
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation?: (int64 | null);
  @minValue(1)
  @maxValue(2147483647)
  contract_rev?: (int64 | null);
  @pattern("^([0-9a-f]{64}|)$")
  check_policy_sha256?: (string | null);
  bundle_revision_id?: (Uuid | null);
  @maxLength(1024)
  worktree_path?: (string | null);
  seed_payload: Record<unknown>;
}

@jsonSchema
model GddPendingStageRequestsView {
  @maxItems(200)
  requests: GddStageRequestView[];
}

@jsonSchema
model GddHumanGrantView {
  grant_id: Uuid;
  task_id: Uuid;
  @minLength(8)
  @maxLength(256)
  action_key: string;
  provider: "github" | "azure_devops";
  @minLength(1)
  @maxLength(256)
  destination_repo: string;
  @minLength(1)
  @maxLength(256)
  target_branch: string;
  @maxLength(256)
  granted_by: string;
}

@jsonSchema
model PrReviewReceiptAck {
  kind: "pr_review_poster";
  @minLength(1)
  @maxLength(256)
  id: string;
  @minLength(1)
  @maxLength(64)
  state: string;
  outcome: "accepted" | "replayed";
}

@jsonSchema
model PrReviewPendingRequest {
  id: Uuid;
  task_id: Uuid;
  @minLength(1)
  @maxLength(256)
  action_key: string;
  @maxLength(64)
  provider: string;
  @minLength(1)
  @maxLength(256)
  repository: string;
  @minValue(0)
  @maxValue(2147483647)
  pr_number: int64;
  head_oid?: (LooseGitOid | null);
  @minLength(1)
  @maxLength(64)
  state: string;
}

@jsonSchema
model PrReviewPendingView {
  @maxItems(200)
  requests: PrReviewPendingRequest[];
}

@jsonSchema
model PrReviewAdmitReceipt {
  request_id: Uuid;
  task_id: Uuid;
  @minLength(1)
  @maxLength(256)
  action_key: string;
  schema_version: string;
  provider: string;
  @maxLength(256)
  project: (string | null);
  @maxLength(256)
  organization: (string | null);
  @maxLength(256)
  repository: string;
  repository_id?: (string | null);
  @minValue(0)
  @maxValue(2147483647)
  pr_number: int64;
  commit_oid: LooseGitOid;
  @maxLength(512)
  expected_actor?: (string | null);
  @maxLength(64)
  event?: (string | null);
  @maxLength(256)
  iteration_id: (string | null);
  body_markdown: string;
  admission_disposition: "fresh" | "replay_readback_only";
}

// ---------------------------------------------------------------- workrooms

@jsonSchema
model WorkroomEventsPage {
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  cut_seq: int64;
  @maxItems(500)
  events: unknown[];
}

@jsonSchema
model WorkroomInboxItem {
  id: Uuid;
  workroom_id?: (Uuid | null);
  thread_id?: (Uuid | null);
  @minValue(1)
  @maxValue(9007199254740991)
  event_seq: int64;
  @minLength(1)
  @maxLength(64)
  kind: string;
  read_at?: (Timestamp | null);
  inserted_at?: (Timestamp | null);
}

@jsonSchema
model WorkroomInboxItems is WorkroomInboxItem[];

@jsonSchema
model WorkroomRedactReceipt {
  event?: unknown;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  replayed: boolean;
}

@jsonSchema
model WorkroomThreadSubscription {
  thread_id: Uuid;
  user_id: Uuid;
  subscribed: true;
}

@jsonSchema
model WorkroomThreadSummary {
  event: unknown;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  thread_id: Uuid;
}

@jsonSchema
model WorkroomAdmitReceipt {
  kind: string;
  run_id: Uuid;
  execution_request_id: Uuid;
  workroom_id: Uuid;
  task_id?: (Uuid | null);
  run_token: string;
  claim_id: Uuid;
  worktree_id?: (Uuid | null);
  local_worktree_id?: (string | null);
  owner_session_id?: (string | null);
  target_agent_profile: string;
  access_mode: string;
  generation: int64;
  runtime_epoch: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  epoch_id: int64;
  stage?: (string | null);
  launch_id?: (string | null);
  receipt_id?: (string | null);
  redaction_version: int64;
  seed_room_seq: int64;
  observed_room_seq: int64;
  seed_sha256: string;
  canonical_seed_json: string;
  seed_payload: Record<unknown>;
  lease_expires_at?: (Timestamp | null);
}

@jsonSchema
model WorkroomSwitchHandoff {
  switch_id: Uuid;
  task_id: Uuid;
  workroom_id?: (Uuid | null);
  worktree_id: Uuid;
  local_worktree_id?: (string | null);
  from_run_id?: (Uuid | null);
  from_fence: Record<unknown>;
  @maxLength(128)
  to_agent_profile?: (string | null);
  @maxLength(256)
  source_session_id?: (string | null);
  @minValue(0)
  @maxValue(9007199254740991)
  source_end_offset?: (int64 | null);
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq_cut?: (int64 | null);
  @maxLength(10000)
  contract?: (string | null);
  plan: string[];
  tail_turns: string[];
  @minLength(1)
  @maxLength(32)
  state: string;
}

@jsonSchema
model WorkroomSwitchCompletionReceipt {
  switch_id: Uuid;
  event?: unknown;
  replayed: boolean;
  @minLength(1)
  @maxLength(32)
  state: string;
  fidelity: Record<unknown>;
  wake_request_id?: (Uuid | null);
  @maxLength(4096)
  error?: (string | null);
}

@jsonSchema
model WorkroomSwitchResumedReceipt {
  switch_id: Uuid;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  resumed: boolean;
  replayed: boolean;
  @minLength(1)
  @maxLength(256)
  observed_native_session_id: string;
  fidelity: Record<unknown>;
}

@jsonSchema
model WorkroomRelayTransferView {
  transfer_id: Uuid;
  task_id?: (Uuid | null);
  workroom_id?: (Uuid | null);
  source_instance_id: Uuid;
  source_worktree_id: Uuid;
  @minLength(1)
  @maxLength(128)
  source_local_worktree_id: string;
  target_instance_id: Uuid;
  candidate_oid: LooseGitOid;
  @pattern("^([0-9a-f]{64}|)$")
  file_manifest_sha256: string;
  manifest: Record<unknown>;
  excluded_paths: string[];
  @minLength(1)
  @maxLength(32)
  state: string;
  consented: boolean;
  consented_at?: (Timestamp | null);
  consented_by_user_id?: (Uuid | null);
  expires_at?: (Timestamp | null);
  completed_at?: (Timestamp | null);
  verified_target_worktree_id?: (Uuid | null);
}

@jsonSchema
model WorkroomRelayConsentReceipt {
  transfer_id: Uuid;
  @minLength(1)
  @maxLength(32)
  state: string;
  replayed: boolean;
  event?: unknown;
}

@jsonSchema
model WorkroomRelayReserveReceipt {
  transfer_id: Uuid;
  @minLength(1)
  @maxLength(32)
  state: string;
  replayed: boolean;
  target_worktree_id?: (Uuid | null);
}

@jsonSchema
model WorkroomRelayReconcileReceipt {
  transfer_id: Uuid;
  @minLength(1)
  @maxLength(32)
  state: string;
  verified_target_worktree_id?: (Uuid | null);
  candidate_oid: LooseGitOid;
}

@jsonSchema
model WorkroomRelayCompleteReceipt {
  transfer_id: Uuid;
  @minLength(1)
  @maxLength(32)
  state: string;
  candidate_oid: LooseGitOid;
  target_instance_id?: (Uuid | null);
  target_worktree_id?: (Uuid | null);
  event?: unknown;
  replayed?: boolean;
}

@jsonSchema
model WorkroomDiffProjectionReceipt {
  task_id: Uuid;
  workroom_id?: (Uuid | null);
  worktree_id?: (Uuid | null);
  diff: Record<unknown>;
}

// ---------------------------------------------------------------- channel reply bodies

@jsonSchema
model WorkroomMutationAck {
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  event_id?: (Uuid | null);
  @minLength(1)
  @maxLength(128)
  client_msg_id?: (string | null);
  replayed: boolean;
  dispositions?: Record<unknown>;
  @minValue(0)
  @maxValue(9007199254740991)
  epoch_id?: (int64 | null);
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq?: (int64 | null);
}

@jsonSchema
model WorkroomCommandList {
  @maxItems(256)
  commands: unknown[];
}

@jsonSchema
model WorkroomSwitchLookup {
  switch: Record<unknown> | null;
}

@jsonSchema
union WorkroomOkReply {
  ack: OperationAck,
  mutation: WorkroomMutationAck,
  driver: RunDriverReceipt,
  switch_receipt: TaskSwitchReceipt,
  switch_lookup: WorkroomSwitchLookup,
  commands: WorkroomCommandList,
  join: WorkroomJoinResponse,
  redaction: WorkroomRedactReceipt,
  diff: WorkroomDiffProjectionReceipt,
}

// ---------------------------------------------------------------- runs

@jsonSchema
model RunStartTurnReceipt {
  replayed: boolean;
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(0)
  @maxValue(9007199254740991)
  observed_room_seq: int64;
  authorized?: boolean;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  dispatched_redaction_version?: (int64 | null);
  dispatched_at?: (Timestamp | null);
  canonical_seed_json?: string;
  @pattern("^([0-9a-f]{64}|)$")
  seed_sha256?: string;
}

@jsonSchema
model RunSteerAppliedReceipt {
  replayed: boolean;
  command_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  seq: int64;
  advanced?: boolean;
  settled: "applied";
}

@jsonSchema
model RunSteerUnappliedReceipt {
  replayed: boolean;
  disposition: "wake" | "steer_unknown";
  @minLength(1)
  @maxLength(32)
  command_state: string;
}

@jsonSchema
model RunRoomMessageReceipt {
  silent: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  event: unknown;
  @maxItems(64)
  wakeups: unknown[];
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
}

@jsonSchema
model RunHeldDraftReceipt {
  replayed?: boolean;
  event?: unknown;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  @minLength(1)
  @maxLength(32)
  state: string;
  reconcile_request_id?: (Uuid | null);
  attempt?: int64;
}

@jsonSchema
model RunApprovalReceipt {
  replayed: boolean;
  approval_id: Uuid;
  @minLength(1)
  @maxLength(32)
  state: string;
  status: string;
  decision?: ("approved" | "rejected" | null);
  event?: unknown;
  @minValue(1)
  @maxValue(9007199254740991)
  seq?: int64;
}

@jsonSchema
model RunDriverReceipt {
  replayed: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation?: (int64 | null);
  pausing: boolean;
  @maxItems(64)
  fenced_effects: unknown[];
  @maxItems(64)
  abort_commands: unknown[];
  @minValue(1)
  @maxValue(9007199254740991)
  event_seq: int64;
  event: unknown;
}

@jsonSchema
model RunGddControlReceipt {
  execution_request_id: Uuid;
  event: unknown;
  replayed: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  @pattern("^[0-9a-f]{64}$")
  check_policy_sha256: string;
  @minValue(1)
  @maxValue(2147483647)
  contract_rev: int64;
  bundle_revision_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  @maxLength(256)
  base_branch: string;
  @minValue(1)
  @maxValue(9007199254740991)
  event_seq: int64;
  @minLength(1)
  @maxLength(32)
  first_stage: string;
  required_stages: string[];
}

@jsonSchema
model TaskSwitchReceipt {
  switch_id: Uuid;
  @minLength(1)
  @maxLength(32)
  state: string;
  event: unknown;
  replayed: boolean;
  @maxItems(64)
  approval_events: unknown[];
  abort_command?: unknown;
}

@jsonSchema
model TaskRelayStageReceipt {
  transfer_id: Uuid;
  task_id: Uuid;
  target_instance_id: Uuid;
  candidate_oid: LooseGitOid;
  @pattern("^([0-9a-f]{64}|)$")
  file_manifest_sha256: string;
  @minLength(1)
  @maxLength(32)
  state: string;
  expires_at?: (Timestamp | null);
}

@jsonSchema
model TaskArtifactPinReceipt {
  task_id: Uuid;
  @minLength(1)
  @maxLength(256)
  artifact_key: string;
  @minLength(1)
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
