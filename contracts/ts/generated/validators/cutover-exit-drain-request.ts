import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverExitDrainRequest = v.strictObject({ drain_id: uuid });
