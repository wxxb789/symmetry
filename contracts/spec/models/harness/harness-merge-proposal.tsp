import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model HarnessMergeProposal {
  schema_version: "symmetry.v2.harness_merge_proposal";
  @minLength(1)
  @maxLength(128)
  proposal_id: string;
  @minLength(1)
  @maxLength(128)
  artifact_id: string;
  @minLength(1)
  @maxLength(1024)
  target_path: string;
  bundle_revision_id: Uuid;
  manifest_sha256: Sha256Hex;
  content_sha256: Sha256Hex;
  @pattern("^([0-9a-f]{64}|)$")
  base_content_sha256?: string;
  @minLength(1)
  @maxLength(65536)
  unified_diff: string;
  @maxItems(64)
  managed_keys: string[];
  @minLength(1)
  @maxLength(65536)
  managed_patch: string;
  preview_sha256: Sha256Hex;
}
