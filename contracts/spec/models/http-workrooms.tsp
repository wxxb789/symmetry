import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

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

@jsonSchema
model WorkroomApprovalReply {
  replayed: boolean;
  approval_id: Uuid;
  @minLength(1)
  @maxLength(32)
  status: string;
  event?: unknown;
  command?: unknown;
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
model WorkroomPlanReply {
  replayed: boolean;
  event?: unknown;
  @minValue(1)
  @maxValue(9007199254740991)
  event_seq: int64;
  @maxItems(200)
  plan: unknown[];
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
  approval: WorkroomApprovalReply,
  plan: WorkroomPlanReply,
}
