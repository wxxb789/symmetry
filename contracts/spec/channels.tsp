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
    "x-transition": {
      phx_join: "workroom-join";
      pull_commands: "pull-commands";
      pull_events: "pull-events";
      "run:chunk": "forward-preview";
      "run:command_ack": "ack-command-delivery";
    };
    "x-idempotency-key": {
      phx_join: "no-durable-key";
      pull_commands: "read-only";
      pull_events: "read-only";
      "run:chunk": "no-durable-key";
      "run:command_ack": "run_id,command_id,command_seq";
    };
    inbound_producers: {
      post_message: "browser";
      pull_commands: "daemon";
      pull_events: "daemon";
      approve_tool: "browser";
      update_plan_item: "browser";
      "run:chunk": "daemon";
      "run:command_ack": "daemon";
    };
    inbound_credentials: {
      post_message: "user_session";
      pull_commands: "instance_token|run_token";
      pull_events: "user_session|instance_token|run_token";
      approve_tool: "user_session";
      update_plan_item: "user_session";
      "run:chunk": "instance_token|run_token";
      "run:command_ack": "instance_token|run_token";
    };
    inbound: {
      post_message: PostMessageRequest;
      pull_commands: WorkroomPullCommandsRequest;
      pull_events: WorkroomPullEventsRequest;
      approve_tool: ApproveToolRequest;
      update_plan_item: UpdatePlanItemRequest;
      "run:chunk": RunChunk;
      "run:command_ack": RunCommandAck;
    };
    inbound_replies: {
      post_message: WorkroomMutationAck;
      pull_commands: WorkroomCommandList;
      pull_events: WorkroomJoinResponse;
      approve_tool: WorkroomApprovalReply;
      update_plan_item: WorkroomPlanReply;
      "run:chunk": WorkroomChunkReply;
      "run:command_ack": WorkroomCommandAckReply;
    };
    outbound: {
      "room:event": RoomEvent;
      "run:token_delta": RunTokenDelta;
      "run:turn_started": RunTurnStartedBroadcast;
      "run:turn_ended": RunTurnEnded;
      "run:command": RunCommandFramePayload;
      "room:state_updated": RoomStateUpdated;
    };
    replies: {
      join_reply: WorkroomJoinResponse;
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
    "x-transition": { phx_join: "fleet-join"; };
    "x-idempotency-key": { phx_join: "no-durable-key"; };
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
    "x-transition": { phx_join: "session-join"; checkin: "session-checkin"; };
    "x-idempotency-key": { phx_join: "no-durable-key"; checkin: "no-durable-key"; };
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
