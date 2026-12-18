import * as v from "valibot";
import { roomEvent } from "./room-event.ts";
import { uuid } from "./uuid.ts";

export const workroomThreadSummary = v.strictObject({ event: roomEvent, seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), thread_id: uuid });
