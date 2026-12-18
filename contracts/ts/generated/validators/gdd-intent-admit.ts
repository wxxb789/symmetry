import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const gddIntentAdmit = v.strictObject({ claim_id: uuid, generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), schema_version: v.optional(v.literal("symmetry.v2.gdd_intent_admit")), run_id: uuid });
