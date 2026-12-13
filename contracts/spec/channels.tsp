import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model ChannelContract {
  workroom: {
    topic: "workroom:*";
    producer: "browser";
    credential: "user_session|instance_token|run_token";
    idempotency: "client_command_id";
    @maxProperties(1)
    body_cap_bytes: 1048576;
    join: WorkroomJoinRequest;
    join_reply: WorkroomJoinResponse;
    inbound: {
      post_message: PostMessageRequest;
      take_driver: DriverCommand;
      pause_takeover: PauseTakeoverRequest;
      switch_agent: SwitchAgentRequest;
      pull_commands: WorkroomJoinRequest;
      pull_events: WorkroomJoinRequest;
      approve_tool: ApproveToolRequest;
      update_plan_item: UpdatePlanItemRequest;
      redact_event: RedactEventRequest;
      "run:chunk": RunChunk;
      "run:command_ack": RunCommandAck;
      "run:turn_started": RunTurnStarted;
      "room:get_switch": RedactEventRequest;
      "run:diff_update": DiffProjectionRequest;
    };
    outbound: {
      "room:event": RoomEvent;
      "run:token_delta": RunTokenDelta;
      "run:turn_started": RunTurnStarted;
      "run:turn_ended": RunTurnEnded;
      "run:command": RunCommandFramePayload;
      "room:diff_updated": RoomDiffUpdated;
      "room:state_updated": RoomStateUpdated;
    };
    replies: {
      join_reply: WorkroomJoinResponse;
      ok: OperationAck;
      error: WireError;
    };
    control_events: {
      disconnect: "disconnect";
    };
  };
  fleet: {
    topic: "fleet:*";
    producer: "browser";
    credential: "user_session|instance_token";
    idempotency: "none";
    body_cap_bytes: 1048576;
    join: WorkroomJoinRequest;
    join_reply: FleetJoinReply;
    inbound: {};
    outbound: {
      presence_state: FleetPresenceState;
      presence_diff: FleetPresenceDiff;
    };
    replies: {
      join_reply: FleetJoinReply;
      error: WireError;
    };
    control_events: {
      disconnect: "disconnect";
    };
  };
  session: {
    topic: "session:*";
    producer: "browser";
    credential: "session_token|instance_token|mcp_token|run_token";
    idempotency: "none";
    body_cap_bytes: 1048576;
    join: WorkroomJoinRequest;
    inbound: {
      checkin: SessionCheckinRequest;
    };
    outbound: {};
    replies: {
      ok: OperationAck;
      error: WireError;
    };
    control_events: {
      disconnect: "session_disconnect";
    };
  };
}
