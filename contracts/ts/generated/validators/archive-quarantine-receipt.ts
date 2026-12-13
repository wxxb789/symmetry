import * as v from "valibot";

export const archiveQuarantineReceipt = v.strictObject({ affected_sessions: v.pipe(v.array(v.unknown()), v.maxLength(500)), flagged_credential_ids: v.pipe(v.array(v.unknown()), v.maxLength(500)), quarantined_turns: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), redacted_revisions: v.pipe(v.array(v.unknown()), v.maxLength(500)), revoked_lease_count: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), rotation_flagged: v.boolean(), turn_ids: v.pipe(v.array(v.unknown()), v.maxLength(500)) });
