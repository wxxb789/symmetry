import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
@extension("dependentRequired", #{
  archive_turn_id: #["archive_session_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_session_id: #["archive_turn_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_incarnation_seq: #["archive_turn_id", "archive_session_id", "archive_turn_seq"],
  archive_turn_seq: #["archive_turn_id", "archive_session_id", "archive_incarnation_seq"],
})
model RoomEvent {
  schema_version: "symmetry.v2.room_event";
  workroom_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind:
    | "message"
    | "held_draft"
    | "redaction_applied"
    | "thread_summary"
    | "plan_updated"
    | "contract_updated"
    | "driver_changed"
    | "relay_state"
    | "switch_receipt"
    | "approval_state"
    | "system_notice";
  thread_id?: Uuid;
  @minLength(1)
  @maxLength(128)
  client_msg_id?: string;
  author_kind: "user" | "agent" | "system";
  author_user_id?: Uuid;
  @minLength(1)
  @maxLength(128)
  author_agent_profile?: string;
  source_run_id?: Uuid;
  @minLength(1)
  @maxLength(256)
  source_turn_id?: string;
  archive_turn_id?: Uuid;
  archive_session_id?: Uuid;
  @minValue(1)
  @maxValue(2147483647)
  archive_incarnation_seq?: int64;
  @minValue(1)
  @maxValue(2147483647)
  archive_turn_seq?: int64;
  is_quarantined?: boolean;
  @maxProperties(64)
  payload: unknown;
  occurred_at: Timestamp;
}

model QuarantinedTombstone {
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind: "quarantined_tombstone";
  redacted_event_id: Uuid;
  occurred_at: Timestamp;
}

@jsonSchema
union RoomEventFramePayload {
  room_event: RoomEvent;
  quarantined_tombstone: QuarantinedTombstone;
}
