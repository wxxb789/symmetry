import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runChunk = v.strictObject({ run_id: uuid, producer_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), chunk_seq: v.pipe(v.number(), v.integer(), v.minValue(1)), text: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 1048576, "maxLength")) });
