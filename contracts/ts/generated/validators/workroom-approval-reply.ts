import * as v from "valibot";
import { roomEvent } from "./room-event.ts";
import { runCommandFramePayload } from "./run-command-frame-payload.ts";
import { uuid } from "./uuid.ts";

export const workroomApprovalReply = v.strictObject({ replayed: v.boolean(), approval_id: uuid, status: v.union([v.literal("approved"), v.literal("rejected")]), event: v.optional(v.nullable(roomEvent)), command: v.optional(v.nullable(runCommandFramePayload)) });
