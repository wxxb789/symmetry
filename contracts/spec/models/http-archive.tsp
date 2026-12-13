import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// ---------------------------------------------------------------- archive

@jsonSchema
model ArchiveMemoryNoteRevisionView {
  note_id: Uuid;
  revision_id: Uuid;
  @minValue(0)
  @maxValue(2147483647)
  revision?: int64;
  disposition?: ("approved" | "rejected");
  @minLength(1)
  @maxLength(32)
  state?: string;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

@jsonSchema
model ArchiveSupersedeNoteView {
  note_id: Uuid;
  superseded_by_note_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
}

@jsonSchema
model ArchiveMemoryNoteList {
  @maxItems(200)
  notes: ArchiveMemoryNoteSummary[];
}

@jsonSchema
model ArchiveMemoryNoteSummary {
  note_id: Uuid;
  @maxLength(256)
  slug: (string | null);
  @minLength(1)
  @maxLength(64)
  state: string;
  @maxLength(64)
  category: (string | null);
  revision_id: Uuid;
  @minLength(1)
  @maxLength(32)
  disposition: string;
  @maxLength(512)
  title: (string | null);
  @maxLength(4096)
  summary_line: (string | null);
}

@jsonSchema
model ArchiveQuarantineReceipt {
  @maxItems(500)
  affected_sessions: unknown[];
  @maxItems(500)
  flagged_credential_ids: unknown[];
  @minValue(0)
  @maxValue(9007199254740991)
  quarantined_turns: int64;
  @maxItems(500)
  redacted_revisions: unknown[];
  @minValue(0)
  @maxValue(9007199254740991)
  revoked_lease_count: int64;
  rotation_flagged: boolean;
  @maxItems(500)
  turn_ids: unknown[];
}

@jsonSchema
model ArchiveSearchReceipt {
  scope: string;
  truncated: boolean;
  @maxLength(64)
  next_cursor?: (string | null);
  @maxItems(500)
  turns: unknown[];
}

@jsonSchema
model ArchiveDreamReceipt {
  job_id: (string | int64);
  project_id: Uuid;
}
