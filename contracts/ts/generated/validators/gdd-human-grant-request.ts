import * as v from "valibot";

export const gddHumanGrantRequest = v.strictObject({ action: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), context: v.optional(v.pipe(v.record(v.string(), v.unknown()), v.check((value) => Object.keys(value).length <= 256, "maxProperties"))), client_command_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength"))) });
