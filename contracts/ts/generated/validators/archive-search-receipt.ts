import * as v from "valibot";

export const archiveSearchReceipt = v.strictObject({ scope: v.string(), truncated: v.boolean(), next_cursor: v.optional(v.nullable(v.string())), turns: v.pipe(v.array(v.unknown()), v.maxLength(500)) });
