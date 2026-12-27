import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { stopProof } from "./stop-proof.ts";
import { uuid } from "./uuid.ts";

const defReceiptLossNote = v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"));
const defSwitchReceiptFidelity = v.strictObject({ converted: v.boolean(), installed: v.boolean(), loaded: v.boolean(), resumed: v.optional(v.nullable(v.boolean())), seeded_target_session_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength"))), losses: v.pipe(v.array(defReceiptLossNote), v.maxLength(32)) });
const defSwitchReceipt = v.strictObject({ schema_version: v.literal("symmetry.v2.switch_receipt"), switch_id: uuid, stop_proof: stopProof, fidelity: defSwitchReceiptFidelity });
const defGddStageReceipt = v.strictObject({ schema_version: v.literal("symmetry.v2.gdd_stage_receipt"), task_id: uuid, stage: v.union([v.literal("implement"), v.literal("simplify"), v.literal("review"), v.literal("gates"), v.literal("publish")]), subject_commit_oid: gitOid, state: v.union([v.literal("succeeded"), v.literal("already_issued"), v.literal("potentially_issued"), v.literal("aborted_before_send"), v.literal("failed"), v.literal("unknown_needs_readback")]), action_key: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9:_-]{8,256}$"))), remote_receipt: v.optional(v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => { if (typeof value !== "object" || value === null || Array.isArray(value)) return true; return Object.keys(value).length <= 64; }, "maxProperties"), v.record(v.string(), v.unknown()))) });

export const receipts = v.union([defSwitchReceipt, defGddStageReceipt]);
