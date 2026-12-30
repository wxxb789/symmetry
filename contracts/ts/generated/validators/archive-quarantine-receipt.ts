import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const archiveQuarantineReceipt = v.strictObject({ affected_sessions: v.array(uuid), flagged_credential_ids: v.array(uuid), quarantined_turns: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), redacted_revisions: v.array(uuid), revoked_lease_count: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), rotation_flagged: v.boolean(), turn_ids: v.array(uuid) });
