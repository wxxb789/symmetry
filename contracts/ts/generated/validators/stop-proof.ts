import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const stopProof = v.strictObject({ run_id: uuid, claim_id: uuid, os_mechanism: v.union([v.literal("windows_job_object"), v.literal("linux_process_group"), v.literal("systemd_scope")]), wait_stopped: v.literal(true) });
