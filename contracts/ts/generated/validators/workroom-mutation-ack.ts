import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomMutationAck = v.strictObject({ seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), event_id: v.optional(v.nullable(uuid)), client_msg_id: v.optional(v.nullable(v.string())), replayed: v.boolean(), dispositions: v.optional(defRecordUnknown), epoch_id: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), room_seq: v.optional(v.nullable(v.pipe(v.number(), v.integer()))) });
