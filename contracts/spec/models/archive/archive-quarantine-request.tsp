import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model ArchiveQuarantineTurnTarget {
  session_id: Uuid;
  @minValue(1)
  @maxValue(2147483647)
  incarnation_seq?: int64;
  @minValue(1)
  @maxValue(2147483647)
  turn_seq: int64;
  all_incarnations?: boolean;
}

model ArchiveQuarantineRequestCommon {
  schema_version: "symmetry.v2.archive_quarantine_request";
  project_id?: Uuid;
  @maxLength(512)
  reason?: string;
  @maxItems(100)
  credential_names?: string[];
}

model ArchiveQuarantineRequestTurnIds is ArchiveQuarantineRequestCommon {
  @minItems(1)
  @maxItems(100)
  turn_ids: Uuid[];
}

model ArchiveQuarantineRequestTurns is ArchiveQuarantineRequestCommon {
  @minItems(1)
  @maxItems(100)
  turns: ArchiveQuarantineTurnTarget[];
}

@jsonSchema
union ArchiveQuarantineRequest {
  turn_ids: ArchiveQuarantineRequestTurnIds;
  turns: ArchiveQuarantineRequestTurns;
}
