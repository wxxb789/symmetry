import * as v from "valibot";

export const redactEventRequest = v.strictObject({ reason: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))), client_command_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength"))) });
