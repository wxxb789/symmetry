import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const diffProjectionRequest = v.strictObject({ claim_id: uuid, run_id: uuid, worktree_id: v.optional(uuid), local_worktree_id: sha256Hex, head: v.optional(looseGitOid), branch: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength"))), dirty: v.optional(v.boolean()), changed_paths: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000))), diff_stat: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8192, "maxLength"))), patch_preview: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8192, "maxLength"))) });
