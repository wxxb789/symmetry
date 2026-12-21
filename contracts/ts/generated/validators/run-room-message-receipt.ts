import * as v from "valibot";
import { roomEvent } from "./room-event.ts";

export const runRoomMessageReceipt = v.strictObject({ silent: v.boolean(), seq: v.nullable(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991))), event: v.nullable(roomEvent), wakeups: v.pipe(v.array(v.unknown()), v.maxLength(64)), room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });
