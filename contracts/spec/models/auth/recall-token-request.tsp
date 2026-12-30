import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model RecallTokenRequest {
  schema_version: "symmetry.v2.recall_token_request";
  @minValue(60)
  @maxValue(43200)
  expires_in_seconds?: int64;
}
