import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const roomStateUpdated = v.strictObject({ workroom_id: uuid, cut_seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), projection_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), worktree_claim: v.optional(v.nullable(defRecordUnknown)), active_runs: v.optional(v.pipe(v.array(v.unknown()), v.maxLength(32))), active_turns: v.optional(v.pipe(v.array(v.unknown()), v.maxLength(256))), gdd_stage: v.optional(v.nullable(defRecordUnknown)), plan: v.optional(v.pipe(v.array(v.unknown()), v.maxLength(200))), diff: v.optional(v.nullable(defRecordUnknown)), pending_approvals: v.optional(v.pipe(v.array(v.unknown()), v.maxLength(32))), latest_switch: v.optional(v.nullable(defRecordUnknown)) });
