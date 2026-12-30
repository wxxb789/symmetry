import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model LoginStartRequest {
  schema_version: "symmetry.v2.login_start_request";
  @pattern("^[A-Za-z0-9_-]{43}$")
  code_challenge: string;
  code_challenge_method: "S256";
  @pattern("^/([^/\\\\][^\\\\]*)?$")
  @maxLength(1024)
  return_to?: string;
}
