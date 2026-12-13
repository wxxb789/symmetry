import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const taskSwitchReceipt = v.strictObject({ switch_id: uuid, state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), event: v.unknown(), replayed: v.boolean(), approval_events: v.pipe(v.array(v.unknown()), v.maxLength(64)), abort_command: v.optional(v.unknown()) });
