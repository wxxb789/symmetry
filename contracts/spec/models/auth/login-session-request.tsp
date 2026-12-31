import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model LoginSessionRequest {
  schema_version: "symmetry.v2.login_session_request";
  @pattern("^[A-Za-z0-9_-]{32,128}$")
  state: string;
  @pattern("^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$")
  @minLength(64)
  @maxLength(16384)
  id_token: string;
}
