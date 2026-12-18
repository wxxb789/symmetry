import * as v from "valibot";
import { roomEventFramePayload } from "./room-event-frame-payload.ts";
import { roomStateUpdated } from "./room-state-updated.ts";
import { runCommandFramePayload } from "./run-command-frame-payload.ts";
import { runTokenDelta } from "./run-token-delta.ts";
import { runTurnEnded } from "./run-turn-ended.ts";
import { runTurnStartedBroadcast } from "./run-turn-started-broadcast.ts";

const defRoomEventFrame = v.strictObject({ event: v.literal("room:event"), payload: roomEventFramePayload });
const defRunCommandFrame = v.strictObject({ event: v.literal("run:command"), payload: runCommandFramePayload });
const defRunTokenDeltaFrame = v.strictObject({ event: v.literal("run:token_delta"), payload: runTokenDelta });
const defRunTurnStartedFrame = v.strictObject({ event: v.literal("run:turn_started"), payload: runTurnStartedBroadcast });
const defRunTurnEndedFrame = v.strictObject({ event: v.literal("run:turn_ended"), payload: runTurnEnded });
const defRoomStateUpdatedFrame = v.strictObject({ event: v.literal("room:state_updated"), payload: roomStateUpdated });

export const workroomLiveFrame = v.union([defRoomEventFrame, defRunCommandFrame, defRunTokenDeltaFrame, defRunTurnStartedFrame, defRunTurnEndedFrame, defRoomStateUpdatedFrame]);
