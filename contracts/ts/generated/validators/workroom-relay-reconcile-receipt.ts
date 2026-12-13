import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { uuid } from "./uuid.ts";

export const workroomRelayReconcileReceipt = v.strictObject({ transfer_id: uuid, state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), verified_target_worktree_id: v.optional(v.nullable(uuid)), candidate_oid: looseGitOid });
