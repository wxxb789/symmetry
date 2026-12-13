import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const portalPendingApproval = v.strictObject({ approval_id: uuid, run_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), status: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), payload: defRecordUnknown, requested_at: v.optional(v.nullable(timestamp)) });
