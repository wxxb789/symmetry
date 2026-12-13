import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { uuid } from "./uuid.ts";

export const prReviewAdmitReceipt = v.strictObject({ request_id: uuid, task_id: uuid, action_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), schema_version: v.string(), provider: v.string(), project: v.nullable(v.string()), organization: v.nullable(v.string()), repository: v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")), repository_id: v.optional(v.nullable(v.string())), pr_number: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)), commit_oid: looseGitOid, expected_actor: v.optional(v.nullable(v.string())), event: v.optional(v.nullable(v.string())), iteration_id: v.nullable(v.string()), body_markdown: v.string(), admission_disposition: v.union([v.literal("fresh"), v.literal("replay_readback_only")]) });
