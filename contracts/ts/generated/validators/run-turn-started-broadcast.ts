import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runTurnStartedBroadcast = v.strictObject({ run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), state_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), redaction_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });
