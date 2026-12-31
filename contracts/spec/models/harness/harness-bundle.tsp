import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model HarnessBundleArtifactFilesItemValue {
  @minLength(1)
  @maxLength(1024)
  path: string;
  @minValue(0)
  @maxValue(511)
  mode: int64;
  @pattern("^[A-Za-z0-9+/]*={0,2}$")
  @minLength(0)
  @maxLength(350000)
  content_base64: string;
}

model HarnessBundleArtifact {
  @minLength(1)
  @maxLength(128)
  id: string;
  kind: "skill" | "rule" | "mcp_server" | "profile";
  @minLength(1)
  @maxLength(256)
  scope: string;
  @minLength(1)
  @maxLength(1024)
  target_path: string;
  @minLength(1)
  @maxLength(64)
  transport: string;
  mixed_config: boolean;
  @maxItems(64)
  managed_keys?: string[];
  @maxProperties(16)
  credential_references?: unknown;
  content_sha256: Sha256Hex;
  @maxItems(64)
  files: HarnessBundleArtifactFilesItemValue[];
}

model HarnessBundleBundleRevision {
  revision_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  revision: int64;
  manifest_sha256: Sha256Hex;
  git_commit_oid: LooseGitOid;
  approved_by_user_id?: (Uuid | null);
  approved_at?: (TimestampNano | null);
  @maxItems(64)
  artifacts: HarnessBundleArtifact[];
}

@jsonSchema
model HarnessBundle {
  schema_version: "symmetry.v2.harness_bundle";
  bundle: (null | HarnessBundleBundleRevision);
}
