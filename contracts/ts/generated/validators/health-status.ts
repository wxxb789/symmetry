import * as v from "valibot";

export const healthStatus = v.strictObject({ status: v.union([v.literal("ok"), v.literal("ready"), v.literal("unavailable")]), version: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")) });
