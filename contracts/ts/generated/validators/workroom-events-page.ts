import * as v from "valibot";
import { roomEventFramePayload } from "./room-event-frame-payload.ts";
import { uuid } from "./uuid.ts";

export const workroomEventsPage = v.strictObject({ workroom_id: uuid, redaction_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), cut_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), events: v.pipe(v.array(roomEventFramePayload), v.maxLength(500)) });
