import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model GddPublicationResultRemoteReceiptValue {
  provider: "github" | "azure_devops";
  outcome: "created" | "updated" | "found" | "posted" | "rejected" | "unverified" | "remote_head_mismatch" | "transport_failed" | "human_confirmation_required" | "aborted_before_send";
  aborted_phase?: "pre_push" | "pre_post" | "preflight" | "journal_error" | "auth_blocked" | "credential_error";
  @minValue(1)
  @maxValue(9007199254740991)
  pr_number?: int64;
  pr_state?: "open" | "closed" | "merged" | "abandoned";
  head_oid?: GitOid;
  commit_oid?: GitOid;
  @minValue(1)
  @maxValue(9007199254740991)
  review_id?: int64;
  @minValue(1)
  @maxValue(9007199254740991)
  iteration_id?: (int64 | null);
  @maxLength(256)
  actor?: (string | null);
  @maxLength(512)
  source_ref?: string;
  @maxLength(512)
  base_ref?: string;
  @maxLength(256)
  fork_source_repository_id?: (string | null);
  verification?: "head_ref_oid" | "fork_source_ref" | "commit_bound" | "iteration_bound" | "none";
  verified_head_oid?: boolean;
  verified_source_ref?: boolean;
  @maxLength(1024)
  detail?: string;
}

@jsonSchema
model GddPublicationResult {
  schema_version: "symmetry.v2.gdd_publication_result";
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key: string;
  task_id: Uuid;
  stage: "publish" | "review";
  subject_commit_oid: GitOid;
  state: "succeeded" | "already_issued" | "potentially_issued" | "aborted_before_send" | "failed" | "unknown_needs_readback";
  remote_receipt: GddPublicationResultRemoteReceiptValue;
}
