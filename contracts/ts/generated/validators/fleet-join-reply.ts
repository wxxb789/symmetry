import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const fleetJoinReply = v.strictObject({ team_id: uuid, presence_state: v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => { if (typeof value !== "object" || value === null || Array.isArray(value)) return true; return Object.keys(value).length <= 1024; }, "maxProperties"), v.record(v.string(), v.unknown())) });
