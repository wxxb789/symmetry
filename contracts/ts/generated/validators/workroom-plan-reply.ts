import * as v from "valibot";

export const workroomPlanReply = v.strictObject({ replayed: v.boolean(), event: v.optional(v.unknown()), event_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), plan: v.pipe(v.array(v.unknown()), v.maxLength(200)) });
