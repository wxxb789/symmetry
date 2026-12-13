import * as v from "valibot";

export const mcpRequest = v.strictObject({ jsonrpc: v.literal("2.0"), id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), method: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), params: v.optional(v.pipe(v.record(v.string(), v.unknown()), v.check((value) => Object.keys(value).length <= 256, "maxProperties"))) });
