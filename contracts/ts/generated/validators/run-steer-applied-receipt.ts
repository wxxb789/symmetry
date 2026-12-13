import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runSteerAppliedReceipt = v.strictObject({ replayed: v.boolean(), command_id: uuid, seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), advanced: v.optional(v.boolean()), settled: v.literal("applied") });
