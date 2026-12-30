import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model HarnessApprovalsApprovalsItemValue {
  @minLength(1)
  @maxLength(128)
  artifact_id: string;
  content_sha256: Sha256Hex;
  approved_by_user_id: Uuid;
  approved_at: TimestampNano;
}

@jsonSchema
model HarnessApprovals {
  schema_version: "symmetry.v2.harness_approvals";
  @maxItems(256)
  approvals: HarnessApprovalsApprovalsItemValue[];
}
