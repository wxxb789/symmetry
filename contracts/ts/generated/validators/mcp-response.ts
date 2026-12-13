import * as v from "valibot";

export const mcpResponse = v.strictObject({ jsonrpc: v.literal("2.0"), id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), result: v.optional(v.unknown()), error: v.optional(v.unknown()) });
