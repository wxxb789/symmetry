import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const archiveDreamReceipt = v.strictObject({ job_id: v.union([v.string(), v.pipe(v.number(), v.integer())]), project_id: uuid });
