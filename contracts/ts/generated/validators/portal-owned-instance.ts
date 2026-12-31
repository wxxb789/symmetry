import * as v from "valibot";
import { portalRegisteredWorktree } from "./portal-registered-worktree.ts";
import { uuid } from "./uuid.ts";

export const portalOwnedInstance = v.strictObject({ instance_id: uuid, hostname: v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")), os: v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")), arch: v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")), worktrees: v.pipe(v.array(portalRegisteredWorktree), v.maxLength(50)) });
