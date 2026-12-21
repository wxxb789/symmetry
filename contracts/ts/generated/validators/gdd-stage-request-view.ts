import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const gddStageRequestView = v.strictObject({ execution_request_id: uuid, workroom_id: v.optional(v.nullable(uuid)), task_id: v.optional(v.nullable(uuid)), kind: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))), stage: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 32, "maxLength")))), access_mode: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 32, "maxLength")))), mode_generation: v.optional(v.nullable(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)))), contract_rev: v.optional(v.nullable(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(2147483647)))), check_policy_sha256: v.optional(v.nullable(v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))))), bundle_revision_id: v.optional(v.nullable(uuid)), worktree_path: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 1024, "maxLength")))), seed_payload: defRecordUnknown });
