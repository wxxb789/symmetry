import * as v from "valibot";
import { executionMode } from "./execution-mode.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const portalWorkroomSummary = v.strictObject({ id: uuid, task_id: v.optional(v.nullable(uuid)), reference: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), title: v.pipe(v.string(), v.check((value) => [...value].length <= 240, "maxLength")), harness: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 8, "maxLength")), execution_mode: executionMode, room_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), updated_at: v.optional(v.nullable(timestamp)) });
