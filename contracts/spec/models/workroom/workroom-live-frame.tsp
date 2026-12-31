import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
union WorkroomLiveFrame {
  room_event: RoomEventFrame,
  run_command: RunCommandFrame,
  run_token_delta: RunTokenDeltaFrame,
  run_turn_started: RunTurnStartedFrame,
  run_turn_ended: RunTurnEndedFrame,
  room_state_updated: RoomStateUpdatedFrame,
}
