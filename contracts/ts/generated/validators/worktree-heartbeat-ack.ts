import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { timestampNano } from "./timestamp-nano.ts";
import { uuid } from "./uuid.ts";

const defWorktreeHeartbeatAckBundleValue = v.strictObject({ revision_id: uuid, revision: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), manifest_sha256: sha256Hex });
const defWorktreeHeartbeatAckReconcileValue = v.strictObject({ local_worktree_id: sha256Hex, reason: v.union([v.literal("control_occupied_daemon_unclaimed"), v.literal("daemon_claimed_control_unoccupied"), v.literal("owner_mismatch")]), authoritative_owner_run_id: v.optional(v.nullable(uuid)), reported_owner_run_id: v.optional(v.nullable(uuid)) });

export const worktreeHeartbeatAck = v.strictObject({ schema_version: v.literal("symmetry.v2.worktree_heartbeat_ack"), instance_id: uuid, team_id: v.optional(uuid), accepted_at: timestampNano, registered_worktrees: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000)), bundle: v.nullable(defWorktreeHeartbeatAckBundleValue), reconcile: v.optional(v.pipe(v.array(defWorktreeHeartbeatAckReconcileValue), v.maxLength(64))) });
