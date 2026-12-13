import * as v from "valibot";

export const pinMemoryNoteRequest = v.strictObject({ pinned: v.boolean(), expected_lock_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))) });
