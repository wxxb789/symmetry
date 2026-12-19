import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runStartTurnReceipt = v.strictObject({ replayed: v.boolean(), run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), observed_room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), state_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), redaction_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), canonical_seed_json: v.string(), seed_sha256: v.pipe(v.string(), v.regex(new RegExp("^[0-9a-f]{64}$"))) });
