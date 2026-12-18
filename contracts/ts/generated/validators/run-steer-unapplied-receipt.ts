import * as v from "valibot";

export const runSteerUnappliedReceipt = v.strictObject({ replayed: v.boolean(), outcome: v.union([v.literal("not_applied_proven"), v.literal("unknown")]), disposition: v.union([v.literal("wake"), v.literal("steer_unknown")]), command_state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")) });
