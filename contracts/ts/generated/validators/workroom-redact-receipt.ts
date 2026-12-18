import * as v from "valibot";
import { roomEvent } from "./room-event.ts";

export const workroomRedactReceipt = v.strictObject({ event: v.optional(v.nullable(roomEvent)), redaction_version: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), replayed: v.boolean() });
