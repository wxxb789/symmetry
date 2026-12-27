import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runProgressRequest = v.strictObject({ claim_id: uuid, observed_room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });
