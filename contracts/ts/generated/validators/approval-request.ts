import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defApprovalPayload = v.strictObject({ tool_name: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), tool: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), command: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))), summary: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))) });

export const approvalRequest = v.strictObject({ claim_id: uuid, generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), workroom_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), approval_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), payload: defApprovalPayload });
