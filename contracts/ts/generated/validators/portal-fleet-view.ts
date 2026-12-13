import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const portalFleetView = v.strictObject({ team_id: uuid, instances: v.pipe(v.array(v.unknown()), v.maxLength(500)), merge_proposals: v.pipe(v.array(v.unknown()), v.maxLength(500)), pending_approvals: v.pipe(v.array(v.unknown()), v.maxLength(500)), revisions: v.pipe(v.array(v.unknown()), v.maxLength(500)), current_bundle: v.optional(v.nullable(defRecordUnknown)) });
