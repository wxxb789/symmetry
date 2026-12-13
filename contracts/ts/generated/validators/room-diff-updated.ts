import * as v from "valibot";
import { roomDiffProjection } from "./room-diff-projection.ts";
import { uuid } from "./uuid.ts";

export const roomDiffUpdated = v.strictObject({ task_id: uuid, workroom_id: uuid, worktree_id: uuid, projection_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), diff: roomDiffProjection });
