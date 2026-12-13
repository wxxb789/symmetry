import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalActiveRun = v.strictObject({ run_id: uuid, access_mode: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), agent_profile: v.optional(v.nullable(v.string())), active_turn_id: v.optional(v.nullable(v.string())), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")) });
