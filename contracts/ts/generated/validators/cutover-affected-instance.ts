import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const cutoverAffectedInstance = v.strictObject({ instance_id: uuid, team_id: uuid, instance_kind: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), hostname: v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")), revoked: v.boolean(), revoked_at: v.optional(v.nullable(timestamp)), reasons: v.array(v.union([v.literal("revoked"), v.literal("unrevoked"), v.literal("worktree"), v.literal("worktree_claim"), v.literal("active_run"), v.literal("active_switch_handoff"), v.literal("pausing_task"), v.literal("active_relay_transfer"), v.literal("unsettled_gdd_intent"), v.literal("unsettled_pr_review")])) });
