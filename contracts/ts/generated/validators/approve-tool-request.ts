import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const approveToolRequest = v.strictObject({ approval_request_id: uuid, decision: v.union([v.literal("approved"), v.literal("rejected")]), client_command_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")) });
