import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverWorktreeClaimResidual = v.strictObject({ instance_id: uuid, worktree_id: uuid, owner_run_id: v.optional(v.nullable(uuid)), active_switch_id: v.optional(v.nullable(uuid)), fenced_until_stop_of_run_id: v.optional(v.nullable(uuid)), lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), reasons: v.array(v.union([v.literal("owner_run"), v.literal("fenced_until_stop_of_run"), v.literal("active_switch")])) });
