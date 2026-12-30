import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model ArchiveSearchRequest {
  schema_version: "symmetry.v2.archive_search_request";
  @minLength(1)
  @maxLength(512)
  query: string;
  scope?: "recall" | "sessions" | "turns" | "memories";
  project_id?: Uuid;
  @minLength(1)
  @maxLength(256)
  repository_slug?: string;
  @minLength(1)
  @maxLength(512)
  file_path?: string;
  author?: Uuid;
  harness?: HarnessKind;
  @minLength(1)
  @maxLength(255)
  branch?: string;
  outcome?: "active" | "succeeded" | "failed" | "aborted" | "unknown";
  since?: Timestamp;
  @minValue(1)
  @maxValue(20)
  limit?: int64;
  @maxLength(64)
  cursor?: string;
}
