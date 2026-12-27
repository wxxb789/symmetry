import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const bindWorktreeReceipt = v.strictObject({ task_id: uuid, host_instance_id: uuid, worktree_id: uuid, local_worktree_id: sha256Hex, driver_revision: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), replayed: v.boolean() });
