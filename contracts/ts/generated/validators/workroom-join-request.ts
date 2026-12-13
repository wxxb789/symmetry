import * as v from "valibot";
import { protocolVersion } from "./protocol-version.ts";

export const workroomJoinRequest = v.strictObject({ protocol_version: v.optional(protocolVersion), after_seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), redaction_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))) });
