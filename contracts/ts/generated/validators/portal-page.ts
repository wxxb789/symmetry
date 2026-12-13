import * as v from "valibot";

export const portalPage = v.strictObject({ items: v.array(v.unknown()), next_cursor: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))), total: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))) });
