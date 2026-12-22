import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverActiveRunResidual = v.strictObject({ run_id: uuid, execution_request_id: uuid, instance_id: uuid, state: v.union([v.literal("claimed"), v.literal("running"), v.literal("stopping")]), generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), access_mode: v.union([v.literal("writer"), v.literal("readonly")]) });
