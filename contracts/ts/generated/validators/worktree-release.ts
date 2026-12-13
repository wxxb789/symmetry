import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

const defWorktreeReleaseStopProofValue = v.strictObject({ wait_stopped: v.literal(true), os_mechanism: v.union([v.literal("windows_job_object"), v.literal("linux_process_group"), v.literal("systemd_scope")]), launch_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), receipt_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")) });

export const worktreeRelease = v.strictObject({ schema_version: v.literal("symmetry.v2.worktree_release"), local_worktree_id: sha256Hex, owner_run_id: uuid, owner_session_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), claim_id: uuid, generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), launch_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), stop_proof: defWorktreeReleaseStopProofValue });
