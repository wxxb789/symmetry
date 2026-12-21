import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const cutoverDrainStatus = v.strictObject({ state: v.union([v.literal("inactive"), v.literal("draining")]), drain_id: v.optional(v.nullable(uuid)), drain_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), state_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), reason: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength")))), entered_by_user_id: v.optional(v.nullable(uuid)), entered_at: v.optional(v.nullable(timestamp)), exited_by_user_id: v.optional(v.nullable(uuid)), exited_at: v.optional(v.nullable(timestamp)), updated_at: v.optional(v.nullable(timestamp)) });
