import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { uuid } from "./uuid.ts";

export const workroomRelayCompleteReceipt = v.strictObject({ transfer_id: uuid, state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), candidate_oid: looseGitOid, target_instance_id: v.optional(v.nullable(uuid)), target_worktree_id: v.optional(v.nullable(uuid)), event: v.optional(v.unknown()), replayed: v.optional(v.boolean()) });
