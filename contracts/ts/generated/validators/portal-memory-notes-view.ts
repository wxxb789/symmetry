import * as v from "valibot";

export const portalMemoryNotesView = v.strictObject({ notes: v.pipe(v.array(v.unknown()), v.maxLength(200)), has_more: v.boolean(), next_cursor: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))) });
