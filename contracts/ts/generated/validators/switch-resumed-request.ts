import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const switchResumedRequest = v.strictObject({ resumed: v.boolean(), run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), native_session_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")) });
