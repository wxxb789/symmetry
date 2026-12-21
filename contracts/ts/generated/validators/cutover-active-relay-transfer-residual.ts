import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverActiveRelayTransferResidual = v.strictObject({ transfer_id: uuid, task_id: uuid, workroom_id: uuid, source_instance_id: uuid, source_worktree_id: uuid, target_instance_id: uuid, verified_target_worktree_id: v.optional(v.nullable(uuid)), state: v.union([v.literal("reserved"), v.literal("rolling_back")]) });
