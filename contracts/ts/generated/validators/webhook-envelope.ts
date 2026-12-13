import * as v from "valibot";

export const webhookEnvelope = v.strictObject({ event: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), payload: v.unknown() });
