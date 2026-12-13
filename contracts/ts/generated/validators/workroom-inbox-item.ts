import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const workroomInboxItem = v.strictObject({ id: uuid, workroom_id: v.optional(v.nullable(uuid)), thread_id: v.optional(v.nullable(uuid)), event_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), kind: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), read_at: v.optional(v.nullable(timestamp)), inserted_at: v.optional(v.nullable(timestamp)) });
