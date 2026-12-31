import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

const defRelayManifestEntry = v.strictObject({ path: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 4096, "maxLength")), mode: v.union([v.literal("100644"), v.literal("100755")]), blob_oid: gitOid, size: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });
const defRelayManifest = v.strictObject({ entries: v.pipe(v.array(defRelayManifestEntry), v.maxLength(20000)), total_bytes: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });

export const relayStageRequest = v.strictObject({ candidate_oid: gitOid, file_manifest_sha256: sha256Hex, target_instance_id: uuid, manifest: defRelayManifest, excluded_paths: v.optional(v.pipe(v.array(v.string()), v.maxLength(512))), ttl_seconds: v.optional(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991))) });
