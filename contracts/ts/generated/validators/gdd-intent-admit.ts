import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const gddIntentAdmit = v.strictObject({ claim_id: uuid, schema_version: v.optional(v.literal("symmetry.v2.gdd_intent_admit")), run_id: uuid });
