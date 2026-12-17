import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model ChannelContract {
  workroom: {
    topic: "workroom:*";
    producer: "browser|daemon";
    credential: "user_session|instance_token|run_token";
    idempotency: "client_command_id";
    body_cap_bytes: 1048576;
    join: WorkroomJoinRequest;
    join_reply: WorkroomJoinResponse;
    inbound_producers: {
      post_message: "browser";
      take_driver: "browser";
      pause_takeover: "browser";
      switch_agent: "browser";
      pull_commands: "daemon";
      pull_events: "daemon";
      approve_tool: "browser";
      update_plan_item: "browser";
      redact_event: "browser";
      "run:chunk": "daemon";
      "run:command_ack": "daemon";
      "run:turn_started": "daemon";
      "room:get_switch": "browser";
      "run:diff_update": "daemon";
    };
    inbound_credentials: {
      post_message: "user_session";
      take_driver: "user_session";
      pause_takeover: "user_session";
      switch_agent: "user_session";
      pull_commands: "instance_token|run_token";
      pull_events: "user_session|instance_token|run_token";
      approve_tool: "user_session";
      update_plan_item: "user_session";
      redact_event: "user_session";
      "run:chunk": "instance_token|run_token";
      "run:command_ack": "instance_token|run_token";
      "run:turn_started": "instance_token|run_token";
      "room:get_switch": "user_session|instance_token|run_token";
      "run:diff_update": "instance_token";
    };
    inbound: {
      post_message: PostMessageRequest;
      take_driver: DriverCommand;
      pause_takeover: PauseTakeoverRequest;
      switch_agent: SwitchAgentRequest;
      pull_commands: WorkroomPullCommandsRequest;
      pull_events: WorkroomPullEventsRequest;
      approve_tool: ApproveToolRequest;
      update_plan_item: UpdatePlanItemRequest;
      redact_event: RedactEventRequest;
      "run:chunk": RunChunk;
      "run:command_ack": RunCommandAck;
      "run:turn_started": RunTurnStarted;
      "room:get_switch": RoomGetSwitchRequest;
      "run:diff_update": DiffProjectionRequest;
    };
    outbound: {
      "room:event": RoomEvent;
      "run:token_delta": RunTokenDelta;
      "run:turn_started": RunTurnStartedBroadcast;
      "run:turn_ended": RunTurnEnded;
      "run:command": RunCommandFramePayload;
      "room:diff_updated": RoomDiffUpdated;
      "room:state_updated": RoomStateUpdated;
    };
    replies: {
      join_reply: WorkroomJoinResponse;
      ok: WorkroomOkReply;
      error: WireError;
    };
    control_events: {
      disconnect: "disconnect";
    };
  };
  fleet: {
    topic: "fleet:*";
    producer: "browser|daemon";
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
    producer: "browser|daemon|mcp";
    credential: "user_session|instance_token|recall_mcp_token|run_token";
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
