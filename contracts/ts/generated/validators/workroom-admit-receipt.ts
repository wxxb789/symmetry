import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomAdmitReceipt = v.strictObject({ kind: v.string(), run_id: uuid, execution_request_id: uuid, workroom_id: uuid, task_id: v.optional(v.nullable(uuid)), run_token: v.string(), claim_id: uuid, worktree_id: v.optional(v.nullable(uuid)), local_worktree_id: v.optional(v.nullable(v.string())), owner_session_id: v.optional(v.nullable(v.string())), target_agent_profile: v.string(), access_mode: v.string(), generation: v.pipe(v.number(), v.integer()), runtime_epoch: v.pipe(v.number(), v.integer()), epoch_id: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), stage: v.optional(v.nullable(v.string())), launch_id: v.optional(v.nullable(v.string())), receipt_id: v.optional(v.nullable(v.string())), redaction_version: v.pipe(v.number(), v.integer()), seed_room_seq: v.pipe(v.number(), v.integer()), observed_room_seq: v.pipe(v.number(), v.integer()), seed_sha256: v.string(), canonical_seed_json: v.string(), seed_payload: defRecordUnknown, lease_expires_at: v.optional(v.nullable(timestamp)) });
