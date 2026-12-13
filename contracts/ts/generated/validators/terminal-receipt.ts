import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const terminalReceipt = v.strictObject({ run_id: uuid, transition_id: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9:_-]{8,128}$"))), state: v.union([v.literal("succeeded"), v.literal("failed"), v.literal("stopped")]), replayed: v.boolean(), outcome: v.union([v.literal("accepted"), v.literal("replayed")]) });
