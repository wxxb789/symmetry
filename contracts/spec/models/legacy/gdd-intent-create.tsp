import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model GddPublicationDestinationGithub {
  provider: "github";
  @minLength(3)
  @maxLength(256)
  repository: string;
  @minLength(1)
  @maxLength(255)
  source_branch: string;
  @minLength(1)
  @maxLength(255)
  target_branch: string;
  @minLength(1)
  @maxLength(256)
  expected_author: string;
  @maxLength(256)
  organization?: string | null;
  @maxLength(256)
  project?: string | null;
  @maxLength(256)
  repository_id?: string | null;
}

model GddPublicationDestinationAzure {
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
  @minLength(1)
  @maxLength(255)
  source_branch: string;
  @minLength(1)
  @maxLength(255)
  target_branch: string;
  @minLength(1)
  @maxLength(256)
  expected_author: string;
  @maxLength(256)
  repository?: string | null;
}

@jsonSchema
union GddPublicationDestination {
  github: GddPublicationDestinationGithub;
  azure_devops: GddPublicationDestinationAzure;
}

model GddStageIntentCreateCommon {
  schema_version?: "symmetry.v2.gdd_intent_create";
  task_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  mode_generation: int64;
  subject_commit_oid: GitOid;
  @minValue(1)
  @maxValue(9007199254740991)
  contract_rev: int64;
  check_policy_sha256: Sha256Hex;
  bundle_revision_id: Uuid;
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key?: string;
}

model GddStageIntentCreateNonPublish is GddStageIntentCreateCommon {
  stage: "implement" | "simplify" | "review" | "gates";
  destination?: GddPublicationDestination | null;
}

model GddStageIntentCreatePublish is GddStageIntentCreateCommon {
  stage: "publish";
  destination: GddPublicationDestination;
}

@jsonSchema
union GddStageIntentCreate {
  non_publish: GddStageIntentCreateNonPublish;
  publish: GddStageIntentCreatePublish;
}
