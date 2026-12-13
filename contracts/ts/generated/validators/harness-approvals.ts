import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { timestampNano } from "./timestamp-nano.ts";
import { uuid } from "./uuid.ts";

const defHarnessApprovalsApprovalsItemValue = v.strictObject({ artifact_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), content_sha256: sha256Hex, approved_by_user_id: uuid, approved_at: timestampNano });

export const harnessApprovals = v.strictObject({ schema_version: v.literal("symmetry.v2.harness_approvals"), approvals: v.pipe(v.array(defHarnessApprovalsApprovalsItemValue), v.maxLength(256)) });
