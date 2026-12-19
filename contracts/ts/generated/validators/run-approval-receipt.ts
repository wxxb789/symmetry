import * as v from "valibot";
import { roomEvent } from "./room-event.ts";
import { uuid } from "./uuid.ts";

export const runApprovalReceipt = v.strictObject({ replayed: v.boolean(), approval_id: uuid, state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), status: v.string(), decision: v.optional(v.union([v.literal("approved"), v.literal("rejected"), v.null()])), event: v.optional(v.nullable(roomEvent)), seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991))) });
