import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomSwitchCompletionReceipt = v.strictObject({ switch_id: uuid, event: v.optional(v.unknown()), replayed: v.boolean(), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), fidelity: defRecordUnknown, wake_request_id: v.optional(v.nullable(uuid)), error: v.optional(v.nullable(v.string())) });
