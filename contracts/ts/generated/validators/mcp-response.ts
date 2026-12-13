import * as v from "valibot";

export const mcpResponse = v.strictObject({ jsonrpc: v.literal("2.0"), id: v.optional(v.union([v.string(), v.pipe(v.number(), v.integer()), v.null()])), result: v.optional(v.unknown()), error: v.optional(v.unknown()) });
