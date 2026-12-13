import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const approvalRequest = v.strictObject({ workroom_id: uuid, turn_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), approval_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), payload: v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => Object.keys(value).length <= 64, "maxProperties"), v.record(v.string(), v.unknown())) });
