import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runCommandFramePayload = v.strictObject({ schema_version: v.optional(v.literal("symmetry.v2.run_command")), id: uuid, run_id: uuid, command_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), kind: v.union([v.literal("steer"), v.literal("abort"), v.literal("approve_tool")]), covered_room_seq: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), payload: v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => Object.keys(value).length <= 64, "maxProperties"), v.record(v.string(), v.unknown())) });
