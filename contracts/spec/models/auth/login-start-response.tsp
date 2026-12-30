import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model LoginStartResponse {
  schema_version: "symmetry.v2.login_start_response";
  @pattern("^[A-Za-z0-9_-]{32,128}$")
  state: string;
  @pattern("^https://login[.]microsoftonline[.]com/")
  @minLength(1)
  @maxLength(2048)
  authorize_url: string;
  expires_at: Timestamp;
}
