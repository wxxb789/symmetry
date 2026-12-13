import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model EnrollRequest {
  schema_version: "symmetry.v2.enroll_request";
  @minLength(64)
  @maxLength(16384)
  access_token: string;
  instance_kind: "member" | "automation";
  @minLength(1)
  @maxLength(255)
  hostname: string;
  os: "windows" | "linux" | "darwin";
  arch: "amd64" | "arm64";
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  machine_fingerprint: string;
}
