import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { uuid } from "./uuid.ts";

export const prReviewPendingRequest = v.strictObject({ id: uuid, task_id: uuid, action_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), provider: v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")), repository: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), pr_number: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)), head_oid: v.optional(v.nullable(looseGitOid)), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")) });
