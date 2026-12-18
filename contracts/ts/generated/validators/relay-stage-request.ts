import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const relayStageRequest = v.strictObject({ candidate_oid: gitOid, file_manifest_sha256: sha256Hex, target_instance_id: uuid, manifest: v.optional(v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => { if (typeof value !== "object" || value === null || Array.isArray(value)) return true; return Object.keys(value).length <= 1024; }, "maxProperties"), v.record(v.string(), v.unknown()))), excluded_paths: v.optional(v.pipe(v.array(v.string()), v.maxLength(512))), ttl_seconds: v.optional(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991))) });
