import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const pauseTakeoverRequest = v.strictObject({ task_id: v.optional(uuid), expected_driver_revision: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), expected_mode_generation: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), client_command_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength"))) });
