import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model PrReviewSubmissionCommon {
  schema_version: "symmetry.v2.pr_review_submission";
  task_id: Uuid;
  request_id?: Uuid;
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key: string;
  admission_disposition: "fresh" | "replay_readback_only";
  @minLength(3)
  @maxLength(256)
  repository: string;
  expected_actor?: string | null;
  @minValue(1)
  @maxValue(9007199254740991)
  pr_number: int64;
  commit_oid: GitOid;
  event: "COMMENT";
  @minLength(1)
  @maxLength(32400)
  body_markdown: string;
}

model PrReviewSubmissionGithub is PrReviewSubmissionCommon {
  provider: "github";
  @maxLength(256)
  organization?: string | null;
  @maxLength(256)
  repository_id?: string | null;
  @maxLength(256)
  project?: string | null;
  @minValue(1)
  @maxValue(9007199254740991)
  iteration_id?: int64 | null;
}

model PrReviewSubmissionAzure is PrReviewSubmissionCommon {
  provider: "azure_devops";
  @minLength(1)
  @maxLength(256)
  organization: string;
  @minLength(1)
  @maxLength(256)
  project: string;
  @minLength(1)
  @maxLength(256)
  repository_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  iteration_id: int64;
}

@jsonSchema
union PrReviewSubmission {
  github: PrReviewSubmissionGithub;
  azure_devops: PrReviewSubmissionAzure;
}
