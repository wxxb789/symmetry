import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const taskRelayStageReceipt = v.strictObject({ transfer_id: uuid, task_id: uuid, target_instance_id: uuid, candidate_oid: looseGitOid, file_manifest_sha256: v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), expires_at: v.optional(v.nullable(timestamp)) });
