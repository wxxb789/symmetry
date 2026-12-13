import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@extension("dependentRequired", #{
  archive_turn_id: #["archive_session_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_session_id: #["archive_turn_id", "archive_incarnation_seq", "archive_turn_seq"],
  archive_incarnation_seq: #["archive_turn_id", "archive_session_id", "archive_turn_seq"],
  archive_turn_seq: #["archive_turn_id", "archive_session_id", "archive_incarnation_seq"],
})
model WorkroomLiveFrameRoomEvent {
  schema_version: "symmetry.v2.room_event";
  workroom_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind: "message" | "held_draft" | "redaction_applied" | "thread_summary" | "plan_updated" | "contract_updated" | "driver_changed" | "relay_state" | "switch_receipt" | "approval_state" | "system_notice";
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

model WorkroomLiveFrameQuarantinedTombstone {
  @minValue(1)
  @maxValue(9007199254740991)
  seq: int64;
  id: Uuid;
  kind: "quarantined_tombstone";
  redacted_event_id: Uuid;
  occurred_at: Timestamp;
}

union WorkroomLiveFrameRoomEventPayload {
  option0: WorkroomLiveFrameRoomEvent;
  option1: WorkroomLiveFrameQuarantinedTombstone;
}

model WorkroomLiveFrameRoomEventFrame {
  event: "room:event";
  payload: WorkroomLiveFrameRoomEventPayload;
}

model WorkroomLiveFrameRunCommandPayload {
  schema_version?: "symmetry.v2.run_command";
  id: Uuid;
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "steer" | "abort" | "approve_tool";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: (int64 | null);
  @maxProperties(64)
  payload: unknown;
}

model WorkroomLiveFrameRunCommandFrame {
  event: "run:command";
  payload: WorkroomLiveFrameRunCommandPayload;
}

model WorkroomLiveFrameRunTokenDeltaPayload {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(1)
  @maxValue(9007199254740991)
  chunk_seq: int64;
  @maxLength(65536)
  text: string;
  tentative?: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  producer_incarnation?: int64;
  reset?: boolean;
  invalidated?: boolean;
}

model WorkroomLiveFrameRunTokenDeltaFrame {
  event: "run:token_delta";
  payload: WorkroomLiveFrameRunTokenDeltaPayload;
}

model WorkroomLiveFrameRunTurnStartedPayload {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
}

model WorkroomLiveFrameRunTurnStartedFrame {
  event: "run:turn_started";
  payload: WorkroomLiveFrameRunTurnStartedPayload;
}

model WorkroomLiveFrameRunTurnEndedPayload {
  run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  turn_id: string;
  outcome: "completed" | "no_reply" | "aborted" | "failed";
}

model WorkroomLiveFrameRunTurnEndedFrame {
  event: "run:turn_ended";
  payload: WorkroomLiveFrameRunTurnEndedPayload;
}

model WorkroomLiveFrameRoomDiffUpdatedPayloadDiffValue {
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
  reported_at?: (string | null);
  @maxLength(8192)
  diff_stat?: string;
  @maxLength(8192)
  patch_preview?: string;
}

model WorkroomLiveFrameRoomDiffUpdatedPayload {
  task_id: Uuid;
  workroom_id: Uuid;
  worktree_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
  diff: WorkroomLiveFrameRoomDiffUpdatedPayloadDiffValue;
}

model WorkroomLiveFrameRoomDiffUpdatedFrame {
  event: "room:diff_updated";
  payload: WorkroomLiveFrameRoomDiffUpdatedPayload;
}

model WorkroomLiveFrameRoomStateUpdatedFramePayloadValue {
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  cut_seq?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  projection_version?: int64;
  worktree_claim?: Record<unknown> | null;
  @maxItems(32)
  active_runs?: unknown[];
  @maxItems(256)
  active_turns?: unknown[];
  gdd_stage?: Record<unknown> | null;
  @maxItems(200)
  plan?: unknown[];
  diff?: Record<unknown> | null;
  @maxItems(32)
  pending_approvals?: unknown[];
  latest_switch?: Record<unknown> | null;
}

model WorkroomLiveFrameRoomStateUpdatedFrame {
  event: "room:state_updated";
  payload: WorkroomLiveFrameRoomStateUpdatedFramePayloadValue;
}

@jsonSchema
union WorkroomLiveFrame {
  option0: WorkroomLiveFrameRoomEventFrame;
  option1: WorkroomLiveFrameRunCommandFrame;
  option2: WorkroomLiveFrameRunTokenDeltaFrame;
  option3: WorkroomLiveFrameRunTurnStartedFrame;
  option4: WorkroomLiveFrameRunTurnEndedFrame;
  option5: WorkroomLiveFrameRoomDiffUpdatedFrame;
  option6: WorkroomLiveFrameRoomStateUpdatedFrame;
}
