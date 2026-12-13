import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomDiffProjectionReceipt = v.strictObject({ task_id: uuid, workroom_id: v.optional(v.nullable(uuid)), worktree_id: v.optional(v.nullable(uuid)), diff: defRecordUnknown });
