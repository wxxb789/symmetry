import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const portalRegisteredWorktree = v.strictObject({ worktree_id: uuid, local_worktree_id: sha256Hex, display_path: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 1024, "maxLength")))), reported_at: v.optional(v.nullable(timestamp)) });
