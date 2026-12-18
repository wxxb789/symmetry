import * as v from "valibot";

export const workroomPullEventsRequest = v.strictObject({ after_seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), redaction_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))) });
