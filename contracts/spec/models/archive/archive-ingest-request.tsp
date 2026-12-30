import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model ArchiveIngestRequestSessionsItemValueTurnsItemValue {
  @minValue(1)
  @maxValue(2147483647)
  incarnation_seq: int64;
  @minValue(1)
  @maxValue(2147483647)
  turn_seq: int64;
  @maxLength(256)
  native_entry_id?: string;
  @maxLength(256)
  parent_entry_id?: string;
  role: "user" | "assistant" | "tool_call" | "tool_result" | "compaction";
  @maxLength(256)
  "model"?: string;
  @maxLength(256)
  tool_name?: string;
  @maxItems(128)
  files_touched?: string[];
  @maxLength(32768)
  content_text: string;
  content_sha256: Sha256Hex;
  structured_payload?: unknown;
  content_truncated?: boolean;
  @minValue(0)
  @maxValue(2147483647)
  omitted_bytes?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  input_tokens?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  output_tokens?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  cost_microusd?: int64;
  is_imported_seed?: boolean;
  occurred_at?: Timestamp;
}

model ArchiveIngestRequestSessionsItemValue {
  @minLength(1)
  @maxLength(256)
  native_session_id: string;
  harness_kind: HarnessKind;
  origin: "symmetry_run" | "local_adhoc";
  @minLength(1)
  @maxLength(256)
  repository_slug?: string;
  run_id?: Uuid;
  @maxLength(255)
  git_branch?: string;
  head_oid?: GitOid;
  started_at: Timestamp;
  last_activity_at: Timestamp;
  outcome?: "active" | "succeeded" | "failed" | "aborted" | "unknown";
  @minLength(1)
  @maxLength(256)
  seeded_from_session_id?: string;
  seeded_from_harness_kind?: HarnessKind;
  @minValue(1)
  @maxValue(2147483647)
  seeded_from_incarnation_seq?: int64;
  @minValue(1)
  @maxValue(2147483647)
  seeded_up_to_turn_seq?: int64;
  @maxItems(100)
  turns: ArchiveIngestRequestSessionsItemValueTurnsItemValue[];
}

@jsonSchema
model ArchiveIngestRequest {
  schema_version: "symmetry.v2.archive_ingest_request";
  batch_id: Uuid;
  instance_id: Uuid;
  @minItems(1)
  @maxItems(32)
  sessions: ArchiveIngestRequestSessionsItemValue[];
}
