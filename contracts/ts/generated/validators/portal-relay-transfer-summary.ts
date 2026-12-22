import * as v from "valibot";
import { looseGitOid } from "./loose-git-oid.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const portalRelayTransferSummary = v.strictObject({ transfer_id: uuid, candidate_oid: looseGitOid, file_manifest_sha256: v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))), manifest: defRecordUnknown, excluded_paths: v.array(v.string()), target_instance_id: uuid, target_hostname: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")))), target_owner_user_id: v.optional(v.nullable(uuid)), target_owner_name: v.pipe(v.string(), v.check((value) => [...value].length <= 120, "maxLength")), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), expires_at: v.optional(v.nullable(timestamp)) });
