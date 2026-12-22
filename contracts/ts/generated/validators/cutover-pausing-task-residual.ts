import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverPausingTaskResidual = v.strictObject({ task_id: uuid, pausing_until_stop_of_run_id: uuid, host_instance_id: v.optional(v.nullable(uuid)) });
