import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model HarnessTeamCredential {
  schema_version: "symmetry.v2.harness_team_credential";
  @minLength(1)
  @maxLength(128)
  name: string;
  @pattern("^[A-Z][A-Z0-9_]{2,63}$")
  provider_key: string;
  @minLength(1)
  @maxLength(8192)
  value: string;
}
