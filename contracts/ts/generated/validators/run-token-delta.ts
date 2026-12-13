import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runTokenDelta = v.strictObject({ run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), chunk_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), text: v.pipe(v.string(), v.check((value) => [...value].length <= 65536, "maxLength")), tentative: v.optional(v.boolean()), producer_incarnation: v.optional(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991))), reset: v.optional(v.boolean()), invalidated: v.optional(v.boolean()) });
