import * as v from "valibot";

export const operationAck = v.strictObject({ ok: v.literal(true), outcome: v.optional(v.string()), replayed: v.optional(v.boolean()) });
