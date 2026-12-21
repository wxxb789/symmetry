import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const workroomMutationAck = v.strictObject({ seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), event_id: v.optional(v.nullable(uuid)), client_msg_id: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")))), replayed: v.boolean(), dispositions: v.optional(v.record(v.string(), v.union([v.literal("wake"), v.literal("steer")]))), epoch_id: v.optional(v.nullable(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)))), room_seq: v.optional(v.nullable(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)))) });
