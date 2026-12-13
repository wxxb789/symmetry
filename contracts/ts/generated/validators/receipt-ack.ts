import * as v from "valibot";

export const receiptAck = v.strictObject({ kind: v.union([v.literal("stop_proof"), v.literal("external_effect")]), id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), replayed: v.boolean(), outcome: v.union([v.literal("accepted"), v.literal("replayed")]) });
