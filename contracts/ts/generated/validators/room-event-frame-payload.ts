import * as v from "valibot";
import { roomEvent } from "./room-event.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defQuarantinedTombstone = v.strictObject({ seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), id: uuid, kind: v.literal("quarantined_tombstone"), redacted_event_id: uuid, occurred_at: timestamp });

export const roomEventFramePayload = v.union([roomEvent, defQuarantinedTombstone]);
