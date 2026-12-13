import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const enrollResponse = v.strictObject({ schema_version: v.literal("symmetry.v2.enroll_response"), instance_id: uuid, instance_token: v.pipe(v.string(), v.regex(new RegExp("^sym_inst_[A-Za-z0-9_-]{32,128}$"))), token_expires_at: timestamp });
