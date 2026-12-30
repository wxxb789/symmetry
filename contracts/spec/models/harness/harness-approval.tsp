import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model HarnessApproval {
  schema_version: "symmetry.v2.harness_approval";
  @minLength(1)
  @maxLength(128)
  artifact_id: string;
  content_sha256: Sha256Hex;
  executable_change_acknowledged: boolean;
}
