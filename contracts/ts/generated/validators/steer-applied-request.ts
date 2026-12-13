import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const steerAppliedRequest = v.strictObject({ turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), covered_room_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), claim_id: uuid, generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)) });
