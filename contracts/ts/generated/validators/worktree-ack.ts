import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const worktreeAck = v.strictObject({ schema_version: v.literal("symmetry.v2.worktree_ack"), instance_id: uuid, worktree_id: v.optional(uuid), local_worktree_id: sha256Hex, owner_run_id: v.optional(v.nullable(uuid)), owner_session_id: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length >= 0, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")))), state: v.union([v.literal("unclaimed"), v.literal("writer")]), lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), outcome: v.union([v.literal("created"), v.literal("updated"), v.literal("retained"), v.literal("released")]) });
