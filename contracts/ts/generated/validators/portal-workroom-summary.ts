import * as v from "valibot";
import { executionMode } from "./execution-mode.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const portalWorkroomSummary = v.strictObject({ id: uuid, task_id: v.nullable(uuid), reference: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 275, "maxLength")), title: v.pipe(v.string(), v.check((value) => [...value].length <= 255, "maxLength")), harness: v.union([v.literal("CX"), v.literal("CC"), v.literal("CP"), v.literal("OMP")]), execution_mode: executionMode, room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), state: v.union([v.literal("idle"), v.literal("attention")]), updated_at: v.nullable(timestamp) });
