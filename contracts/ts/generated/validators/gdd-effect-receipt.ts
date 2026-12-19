import * as v from "valibot";
import { gddPublicationResult } from "./gdd-publication-result.ts";
import { gitOid } from "./git-oid.ts";
import { uuid } from "./uuid.ts";

const defGddStageReceipt = v.strictObject({ schema_version: v.literal("symmetry.v2.gdd_stage_receipt"), task_id: uuid, stage: v.union([v.literal("implement"), v.literal("simplify"), v.literal("review"), v.literal("gates"), v.literal("publish")]), subject_commit_oid: gitOid, state: v.union([v.literal("succeeded"), v.literal("already_issued"), v.literal("potentially_issued"), v.literal("aborted_before_send"), v.literal("failed"), v.literal("unknown_needs_readback")]), action_key: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9:_-]{8,256}$"))), remote_receipt: v.optional(v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => { if (typeof value !== "object" || value === null || Array.isArray(value)) return true; return Object.keys(value).length <= 64; }, "maxProperties"), v.record(v.string(), v.unknown()))) });

export const gddEffectReceipt = v.union([gddPublicationResult, defGddStageReceipt]);
