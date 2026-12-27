import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runFence = v.strictObject({ run_id: uuid, claim_id: uuid, lease_token: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), instance_id: uuid });
