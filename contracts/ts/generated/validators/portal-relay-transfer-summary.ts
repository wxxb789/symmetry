import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { looseGitOid } from "./loose-git-oid.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRelayManifestEntry = v.strictObject({ path: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 4096, "maxLength")), mode: v.union([v.literal("100644"), v.literal("100755")]), blob_oid: gitOid, size: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });
const defRelayManifest = v.strictObject({ entries: v.pipe(v.array(defRelayManifestEntry), v.maxLength(20000)), total_bytes: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });

export const portalRelayTransferSummary = v.strictObject({ transfer_id: uuid, candidate_oid: looseGitOid, file_manifest_sha256: v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))), manifest: defRelayManifest, excluded_paths: v.array(v.string()), target_instance_id: uuid, target_hostname: v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength"))), target_owner_user_id: v.nullable(uuid), target_owner_name: v.string(), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), expires_at: v.nullable(timestamp) });
