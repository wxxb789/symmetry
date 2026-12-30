import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

union AuthConfigBrowserScopesItemUnion {
  option0: "openid";
  option1: "profile";
  option2: "email";
}

@jsonSchema
model AuthConfig {
  schema_version: "symmetry.v2.auth_config";
  @pattern("^https://login[.]microsoftonline[.]com/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/v2[.]0$")
  @minLength(1)
  @maxLength(512)
  authority_url: string;
  client_id: Uuid;
  tenant_id: Uuid;
  @minItems(1)
  @maxItems(3)
  @uniqueItems
  browser_scopes: AuthConfigBrowserScopesItemUnion[];
  @pattern("^api://[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/Instance[.]Enroll$")
  @maxLength(256)
  enroll_scope: string;
  @pattern("^https://")
  @maxLength(512)
  jwks_url?: string;
}
