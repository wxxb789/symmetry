import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runTurnEnded = v.strictObject({ run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), outcome: v.union([v.literal("completed"), v.literal("no_reply"), v.literal("aborted"), v.literal("failed")]) });
