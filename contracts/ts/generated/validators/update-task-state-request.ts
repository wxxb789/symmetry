import * as v from "valibot";

export const updateTaskStateRequest = v.strictObject({ state: v.union([v.literal("open"), v.literal("in_progress"), v.literal("in_review"), v.literal("blocked"), v.literal("done"), v.literal("archived")]), expected_lock_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))) });
