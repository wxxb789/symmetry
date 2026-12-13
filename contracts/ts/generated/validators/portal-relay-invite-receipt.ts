import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalRelayInviteReceipt = v.strictObject({ workroom_id: uuid, event_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), invited_user_id: uuid, invited_display_name: v.pipe(v.string(), v.check((value) => [...value].length <= 120, "maxLength")), state: v.literal("invited"), driver_transferred: v.boolean(), replayed: v.boolean() });
