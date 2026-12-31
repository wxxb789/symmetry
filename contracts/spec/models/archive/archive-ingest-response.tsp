import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model ArchiveIngestResponseSessionsItemValueTurnsItemValue {
  turn_id: Uuid;
  @minValue(1)
  @maxValue(2147483647)
  source_incarnation_seq: int64;
  @minValue(1)
  incarnation_seq: int64;
  @minValue(1)
  turn_seq: int64;
  replayed: boolean;
}

model ArchiveIngestResponseSessionsItemValue {
  session_id: Uuid;
  harness_kind: HarnessKind;
  @minLength(1)
  @maxLength(256)
  native_session_id: string;
  @minValue(1)
  incarnation_seq: int64;
  turns: ArchiveIngestResponseSessionsItemValueTurnsItemValue[];
}

@jsonSchema
model ArchiveIngestResponse {
  schema_version: "symmetry.v2.archive_ingest_response";
  batch_id: Uuid;
  replayed?: boolean;
  sessions: ArchiveIngestResponseSessionsItemValue[];
}
