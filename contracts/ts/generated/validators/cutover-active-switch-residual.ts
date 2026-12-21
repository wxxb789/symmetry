import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverActiveSwitchResidual = v.strictObject({ handoff_id: uuid, switch_id: uuid, task_id: uuid, worktree_id: uuid, from_run_id: uuid, to_run_id: v.optional(v.nullable(uuid)), state: v.union([v.literal("pending"), v.literal("stop_proven")]) });
