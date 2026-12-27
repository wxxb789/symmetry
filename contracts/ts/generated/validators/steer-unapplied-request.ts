import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const steerUnappliedRequest = v.strictObject({ claim_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), status: v.union([v.literal("not_applied_proven"), v.literal("unknown")]) });
