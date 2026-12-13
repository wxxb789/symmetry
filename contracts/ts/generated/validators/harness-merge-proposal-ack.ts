import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { timestampNano } from "./timestamp-nano.ts";

export const harnessMergeProposalAck = v.strictObject({ schema_version: v.literal("symmetry.v2.harness_merge_proposal_ack"), proposal_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), artifact_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), state: v.union([v.literal("pending"), v.literal("consented"), v.literal("applied"), v.literal("superseded")]), preview_sha256: v.optional(sha256Hex), updated_at: timestampNano });
