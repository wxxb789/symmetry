import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- cutover drain / inventory

@jsonSchema
model CutoverEnterDrainRequest {
  @maxLength(512)
  reason?: string;
}

@jsonSchema
model CutoverExitDrainRequest {
  drain_id: Uuid;
}

@jsonSchema
model CutoverDrainStatus {
  state: "inactive" | "draining";
  drain_id?: (Uuid | null);
  @minValue(0)
  @maxValue(9007199254740991)
  drain_epoch: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  state_version: int64;
  @maxLength(512)
  reason?: (string | null);
  entered_by_user_id?: (Uuid | null);
  entered_at?: (Timestamp | null);
  exited_by_user_id?: (Uuid | null);
  exited_at?: (Timestamp | null);
  updated_at?: (Timestamp | null);
}

@jsonSchema
model CutoverAffectedInstance {
  instance_id: Uuid;
  team_id: Uuid;
  @minLength(1)
  @maxLength(32)
  instance_kind: string;
  @maxLength(256)
  hostname: string;
  revoked: boolean;
  revoked_at?: (Timestamp | null);
  reasons: (
    | "revoked"
    | "unrevoked"
    | "worktree"
    | "worktree_claim"
    | "active_run"
    | "active_switch_handoff"
    | "pausing_task"
    | "active_relay_transfer"
    | "unsettled_gdd_intent"
    | "unsettled_pr_review"
  )[];
}

@jsonSchema
model CutoverWorktreeClaimResidual {
  instance_id: Uuid;
  worktree_id: Uuid;
  owner_run_id?: (Uuid | null);
  active_switch_id?: (Uuid | null);
  fenced_until_stop_of_run_id?: (Uuid | null);
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
  reasons: ("owner_run" | "fenced_until_stop_of_run" | "active_switch")[];
}

@jsonSchema
model CutoverActiveRunResidual {
  run_id: Uuid;
  execution_request_id: Uuid;
  instance_id: Uuid;
  state: "claimed" | "running" | "stopping";
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
  access_mode: "writer" | "readonly";
}

@jsonSchema
model CutoverActiveSwitchResidual {
  handoff_id: Uuid;
  switch_id: Uuid;
  task_id: Uuid;
  worktree_id: Uuid;
  from_run_id: Uuid;
  to_run_id?: (Uuid | null);
  state: "pending" | "stop_proven";
}

@jsonSchema
model CutoverPausingTaskResidual {
  task_id: Uuid;
  pausing_until_stop_of_run_id: Uuid;
  host_instance_id?: (Uuid | null);
}

@jsonSchema
model CutoverActiveRelayTransferResidual {
  transfer_id: Uuid;
  task_id: Uuid;
  workroom_id: Uuid;
  source_instance_id: Uuid;
  source_worktree_id: Uuid;
  target_instance_id: Uuid;
  verified_target_worktree_id?: (Uuid | null);
  state: "reserved" | "rolling_back";
}

@jsonSchema
model CutoverUnsettledGddIntentResidual {
  intent_id: Uuid;
  task_id: Uuid;
  stage: "implement" | "simplify" | "review" | "gates" | "publish";
  @minLength(1)
  @maxLength(512)
  action_key: string;
  state: "dispatch_admitted" | "running" | "potentially_issued" | "unknown_needs_readback";
  admitted_instance_id?: (Uuid | null);
  admitted_run_id?: (Uuid | null);
}

@jsonSchema
model CutoverUnsettledPrReviewResidual {
  request_id: Uuid;
  task_id?: (Uuid | null);
  @minLength(1)
  @maxLength(512)
  action_key: string;
  state: "dispatch_admitted" | "potentially_issued" | "unknown_needs_readback";
  admitted_instance_id?: (Uuid | null);
  assigned_poster_instance_id?: (Uuid | null);
}

@jsonSchema
model CutoverResiduals {
  worktree_claims: CutoverWorktreeClaimResidual[];
  active_runs: CutoverActiveRunResidual[];
  active_switch_handoffs: CutoverActiveSwitchResidual[];
  pausing_tasks: CutoverPausingTaskResidual[];
  active_relay_transfers: CutoverActiveRelayTransferResidual[];
  unsettled_gdd_intents: CutoverUnsettledGddIntentResidual[];
  unsettled_pr_reviews: CutoverUnsettledPrReviewResidual[];
}

@jsonSchema
model CutoverAffectedFleetInventory {
  drain: CutoverDrainStatus;
  drain_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  drain_epoch: int64;
  @pattern("^[0-9a-f]{64}$")
  revision: string;
  control_drained: boolean;
  @minValue(0)
  @maxValue(9007199254740991)
  instance_count: int64;
  instances: CutoverAffectedInstance[];
  residuals: CutoverResiduals;
}
