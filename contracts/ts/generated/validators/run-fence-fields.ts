import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const runFenceFields = v.strictObject({ claim_id: uuid });
