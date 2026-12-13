import * as v from "valibot";

export const updatePlanItemRequest = v.strictObject({ item_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), state: v.union([v.literal("pending"), v.literal("in_progress"), v.literal("done"), v.literal("blocked")]), client_command_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")) });
