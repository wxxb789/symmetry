import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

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
model GddStageIntent {
  id?: Uuid;
  schema_version: "symmetry.v2.gdd_stage_intent";
  task_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  stage: "implement" | "simplify" | "review" | "gates" | "publish";
  subject_commit_oid: GitOid;
  @minValue(1)
  @maxValue(9007199254740991)
  contract_rev: int64;
  check_policy_sha256: Sha256Hex;
  bundle_revision_id?: Uuid;
  admitted_instance_id?: (Uuid | null);
  admitted_run_id?: (Uuid | null);
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key: string;
  outcome?: "created" | "replayed" | "accepted";
  admission_disposition?: "fresh" | "replay_readback_only";
  destination?: (GddStageIntentDestinationValue | null);
  human_grant?: (GddStageIntentHumanGrantValue | null);
  isolated_vcs_custody_verified?: boolean;
  isolated_vcs_provider?: "github" | "azure_devops" | null;
  @maxLength(256)
  isolated_vcs_principal?: (string | null);
  @maxLength(256)
  isolated_vcs_credential_fingerprint?: (string | null);
  state: "pending" | "dispatch_admitted" | "running" | "succeeded" | "already_issued" | "potentially_issued" | "aborted_before_send" | "failed" | "unknown_needs_readback" | "superseded";
  @maxProperties(64)
  remote_receipt?: (unknown | null);
}
