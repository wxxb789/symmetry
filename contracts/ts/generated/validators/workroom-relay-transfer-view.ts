import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomRelayTransferView = v.strictObject({ transfer_id: uuid, task_id: v.optional(v.nullable(uuid)), workroom_id: v.optional(v.nullable(uuid)), source_instance_id: uuid, source_worktree_id: uuid, source_local_worktree_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), target_instance_id: uuid, candidate_oid: looseGitOid, file_manifest_sha256: v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))), manifest: defRecordUnknown, excluded_paths: v.array(v.string()), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), consented: v.boolean(), consented_at: v.optional(v.nullable(timestamp)), consented_by_user_id: v.optional(v.nullable(uuid)), expires_at: v.optional(v.nullable(timestamp)), completed_at: v.optional(v.nullable(timestamp)), verified_target_worktree_id: v.optional(v.nullable(uuid)) });
