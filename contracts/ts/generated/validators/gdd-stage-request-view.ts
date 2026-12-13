import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const gddStageRequestView = v.strictObject({ execution_request_id: uuid, workroom_id: v.optional(v.nullable(uuid)), task_id: v.optional(v.nullable(uuid)), kind: v.optional(v.nullable(v.string())), stage: v.optional(v.nullable(v.string())), access_mode: v.optional(v.nullable(v.string())), mode_generation: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), contract_rev: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), check_policy_sha256: v.optional(v.nullable(v.string())), bundle_revision_id: v.optional(v.nullable(uuid)), worktree_path: v.optional(v.nullable(v.string())), seed_payload: defRecordUnknown });
