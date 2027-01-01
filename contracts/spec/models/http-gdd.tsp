import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- GDD

model GddStageIntentDestinationValue {
  provider?: "github" | "azure_devops";
  @maxLength(256)
  repository?: (string | null);
  @maxLength(256)
  organization?: (string | null);
  @maxLength(256)
  "project"?: (string | null);
  @maxLength(256)
  repository_id?: (string | null);
  @maxLength(255)
  source_branch?: (string | null);
  @maxLength(255)
  target_branch?: (string | null);
  @maxLength(256)
  expected_author?: (string | null);
}

model GddStageIntentHumanGrantValue {
  grant_id: Uuid;
  task_id: Uuid;
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key: string;
  provider: "github" | "azure_devops";
  @minLength(1)
  @maxLength(256)
  destination_repo: string;
  @minLength(1)
  @maxLength(255)
  target_branch: string;
  @minLength(1)
  @maxLength(256)
  granted_by: string;
}

@jsonSchema
model GddStageIntentView {
  id: Uuid;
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
  check_policy_sha256: Sha256Hex;
  bundle_revision_id: Uuid;
  admitted_instance_id?: (Uuid | null);
  admitted_run_id?: (Uuid | null);
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key: string;
  destination?: (GddStageIntentDestinationValue | null);
  human_grant?: (GddStageIntentHumanGrantValue | null);
  isolated_vcs_custody_verified?: boolean;
  isolated_vcs_provider?: "github" | "azure_devops" | null;
  @maxLength(255)
  isolated_vcs_principal?: (string | null);
  isolated_vcs_credential_fingerprint?: (Sha256Hex | null);
  state: "pending" | "dispatch_admitted" | "running" | "succeeded" | "already_issued" | "potentially_issued" | "aborted_before_send" | "failed" | "unknown_needs_readback" | "superseded";
  @maxProperties(64)
  remote_receipt?: (Record<unknown> | null);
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
  local_worktree_id?: (Sha256Hex | null);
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
  @maxLength(255)
  action_key: string;
  provider: "github" | "azure_devops";
  @minLength(1)
  @maxLength(255)
  destination_repo: string;
  @minLength(1)
  @maxLength(255)
  target_branch: string;
  @maxLength(255)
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
