import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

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
