import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- instances

@jsonSchema
model InstancePosterAuthorizationView {
  instance_id: Uuid;
  dedicated_poster: boolean;
  @maxLength(64)
  poster_provider?: (string | null);
  @maxLength(256)
  poster_actor?: (string | null);
}

@jsonSchema
model InstanceVcsCustodyView {
  instance_id: Uuid;
  isolated_vcs_custody_verified: boolean;
  @maxLength(64)
  isolated_vcs_provider?: (string | null);
  @maxLength(256)
  isolated_vcs_principal?: (string | null);
  @pattern("^([0-9a-f]{64}|)$")
  isolated_vcs_credential_fingerprint?: (string | null);
}
