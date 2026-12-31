import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- runs

@jsonSchema
model RunProgressReceipt {
  run_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  observed_room_seq: int64;
  lease_expires_at: Timestamp;
}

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
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  state_version: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  canonical_seed_json: string;
  @pattern("^[0-9a-f]{64}$")
  seed_sha256: string;
}

@jsonSchema
model RunSteerAppliedReceipt {
  replayed: boolean;
  command_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  seq: int64;
  advanced?: boolean;
  outcome: SteerOutcome.applied;
}

@jsonSchema
model RunSteerUnappliedReceipt {
  replayed: boolean;
  outcome: SteerOutcome.not_applied_proven | SteerOutcome.unknown_outcome;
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
  seq: (int64 | null);
  event: RoomEvent | null;
  @maxItems(64)
  wakeups: unknown[];
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
}

@jsonSchema
model RunHeldDraftReceipt {
  replayed?: boolean;
  event?: RoomEvent | null;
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
  event?: RoomEvent | null;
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
  /** The room sequence of the driver event, or the current room_seq (0 for an empty room) when the caller already drives. */
  @minValue(0)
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
model BindWorktreeReceipt {
  task_id: Uuid;
  host_instance_id: Uuid;
  worktree_id: Uuid;
  local_worktree_id: Sha256Hex;
  @minValue(1)
  @maxValue(9007199254740991)
  driver_revision: int64;
  replayed: boolean;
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
