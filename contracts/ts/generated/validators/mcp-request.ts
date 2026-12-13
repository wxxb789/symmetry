import * as v from "valibot";

export const mcpRequest = v.strictObject({ jsonrpc: v.literal("2.0"), id: v.optional(v.union([v.string(), v.pipe(v.number(), v.integer()), v.null()])), method: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), params: v.optional(v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => Object.keys(value).length <= 256, "maxProperties"), v.record(v.string(), v.unknown()))) });
