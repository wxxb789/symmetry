import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const workroomThreadSummary = v.strictObject({ event: v.unknown(), seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), thread_id: uuid });
