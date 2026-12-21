import * as v from "valibot";
import { cutoverAffectedInstance } from "./cutover-affected-instance.ts";
import { cutoverDrainStatus } from "./cutover-drain-status.ts";
import { cutoverResiduals } from "./cutover-residuals.ts";
import { uuid } from "./uuid.ts";

export const cutoverAffectedFleetInventory = v.strictObject({ drain: cutoverDrainStatus, drain_id: uuid, drain_epoch: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), revision: v.pipe(v.string(), v.regex(new RegExp("^[0-9a-f]{64}$"))), control_drained: v.boolean(), instance_count: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), instances: v.array(cutoverAffectedInstance), residuals: cutoverResiduals });
