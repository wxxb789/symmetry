import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model EnrollResponse {
  schema_version: "symmetry.v2.enroll_response";
  instance_id: Uuid;
  @pattern("^sym_inst_[A-Za-z0-9_-]{32,128}$")
  instance_token: string;
  token_expires_at: Timestamp;
}
