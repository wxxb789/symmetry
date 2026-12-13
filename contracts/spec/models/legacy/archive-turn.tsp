import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model ArchiveTurn {
  schema_version: "symmetry.v2.archive_turn";
  turn_id: Uuid;
  session_id: Uuid;
  @minValue(1)
  @maxValue(2147483647)
  incarnation_seq: int64;
  @minValue(1)
  @maxValue(2147483647)
  turn_seq: int64;
  @maxLength(256)
  native_entry_id?: string;
  is_imported_seed?: boolean;
  role: "user" | "assistant" | "tool_call" | "tool_result" | "compaction";
  @maxItems(128)
  @uniqueItems
  files_touched: string[];
  @maxLength(32768)
  content_text: string;
  truncated: boolean;
}
