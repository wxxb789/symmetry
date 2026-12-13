import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const fleetJoinReply = v.strictObject({ team_id: uuid, presence_state: v.pipe(v.record(v.string(), v.unknown()), v.check((value) => Object.keys(value).length <= 1024, "maxProperties")) });
