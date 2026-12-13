import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const runStartTurnReceipt = v.strictObject({ replayed: v.boolean(), run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), observed_room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), authorized: v.optional(v.boolean()), redaction_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), dispatched_redaction_version: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), dispatched_at: v.optional(v.nullable(timestamp)), canonical_seed_json: v.optional(v.string()), seed_sha256: v.optional(v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$")))) });
