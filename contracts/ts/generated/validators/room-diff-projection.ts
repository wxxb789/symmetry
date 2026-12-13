import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";

export const roomDiffProjection = v.strictObject({ branch: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength"))), head: looseGitOid, dirty: v.boolean(), changed_paths: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000)), reported_at: v.optional(v.nullable(v.string())), diff_stat: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8192, "maxLength"))), patch_preview: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8192, "maxLength"))) });
