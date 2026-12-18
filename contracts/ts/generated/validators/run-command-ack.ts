import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runCommandAck = v.strictObject({ claim_id: uuid, generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), run_id: uuid, command_id: uuid, command_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), outcome: v.optional(v.union([v.literal("applied"), v.literal("rejected"), v.literal("unknown")])), turn_id: v.optional(v.string()), applied_in_turn_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength"))) });
