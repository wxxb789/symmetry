import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const runProgressReceipt = v.strictObject({ run_id: uuid, observed_room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), lease_expires_at: timestamp });
