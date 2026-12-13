import * as v from "valibot";

export const runSteerUnappliedReceipt = v.strictObject({ replayed: v.boolean(), disposition: v.union([v.literal("wake"), v.literal("steer_unknown")]), command_state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")) });
