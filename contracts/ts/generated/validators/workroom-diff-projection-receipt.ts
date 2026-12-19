import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRoomDiffProjection = v.strictObject({ branch: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength"))), head: looseGitOid, dirty: v.boolean(), changed_paths: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000)), run_id: v.optional(v.nullable(uuid)), reported_at: v.optional(v.nullable(timestamp)), diff_stat: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8192, "maxLength"))), patch_preview: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8192, "maxLength"))) });

export const workroomDiffProjectionReceipt = v.strictObject({ task_id: uuid, workroom_id: v.optional(v.nullable(uuid)), worktree_id: v.optional(v.nullable(uuid)), diff: defRoomDiffProjection });
