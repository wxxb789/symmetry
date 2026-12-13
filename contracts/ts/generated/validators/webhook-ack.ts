import * as v from "valibot";

export const webhookAck = v.strictObject({ delivery_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), request_id: v.optional(v.nullable(v.string())), provider: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength"))), status: v.union([v.literal("accepted"), v.literal("duplicate"), v.literal("ignored")]), duplicate: v.optional(v.boolean()) });
