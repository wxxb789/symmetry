import * as v from "valibot";
import { roomEvent } from "./room-event.ts";

const defRoomPlanItem = v.strictObject({ item_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), title: v.pipe(v.string(), v.check((value) => [...value].length <= 4096, "maxLength")), state: v.union([v.literal("pending"), v.literal("in_progress"), v.literal("done"), v.literal("blocked")]), ordinal: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });

export const workroomPlanReply = v.strictObject({ replayed: v.boolean(), event: v.optional(v.nullable(roomEvent)), event_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), plan: v.pipe(v.array(defRoomPlanItem), v.maxLength(200)) });
