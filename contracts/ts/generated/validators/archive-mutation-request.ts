import * as v from "valibot";

export const archiveMutationRequest = v.strictObject({ reason: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))), body: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 32768, "maxLength"))), expected_lock_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))) });
