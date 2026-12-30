import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model AuthSessionUserValue {
  id: Uuid;
  @minLength(3)
  @maxLength(320)
  email?: string;
  @minLength(1)
  @maxLength(200)
  display_name: string;
}

@jsonSchema
model AuthSession {
  schema_version: "symmetry.v2.auth_session";
  expires_at: Timestamp;
  @pattern("^[A-Za-z0-9_-]{32,128}$")
  csrf_token: string;
  group_revalidation_required?: boolean;
  user: AuthSessionUserValue;
}
