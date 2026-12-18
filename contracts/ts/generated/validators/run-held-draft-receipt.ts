import * as v from "valibot";
import { roomEvent } from "./room-event.ts";
import { uuid } from "./uuid.ts";

export const runHeldDraftReceipt = v.strictObject({ replayed: v.optional(v.boolean()), event: v.optional(v.nullable(roomEvent)), seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), reconcile_request_id: v.optional(v.nullable(uuid)), attempt: v.optional(v.pipe(v.number(), v.integer())) });
