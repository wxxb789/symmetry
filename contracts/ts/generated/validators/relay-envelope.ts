import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defRelayEnvelopeConsentValue = v.strictObject({ approved_by: uuid, approved_at: timestamp });

export const relayEnvelope = v.strictObject({ schema_version: v.literal("symmetry.v2.relay_envelope"), relay_id: uuid, workroom_id: uuid, candidate_oid: gitOid, destination: v.union([v.literal("github"), v.literal("azure_devops")]), file_count: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(5000)), expires_at: timestamp, consent: defRelayEnvelopeConsentValue });
