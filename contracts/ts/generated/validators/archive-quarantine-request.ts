import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defArchiveQuarantineRequestTurnIds = v.strictObject({ schema_version: v.literal("symmetry.v2.archive_quarantine_request"), project_id: v.optional(uuid), reason: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))), credential_names: v.optional(v.pipe(v.array(v.string()), v.maxLength(100))), turn_ids: v.pipe(v.array(uuid), v.minLength(1), v.maxLength(100)) });
const defArchiveQuarantineTurnTarget = v.strictObject({ session_id: uuid, incarnation_seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(2147483647))), turn_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(2147483647)), all_incarnations: v.optional(v.boolean()) });
const defArchiveQuarantineRequestTurns = v.strictObject({ schema_version: v.literal("symmetry.v2.archive_quarantine_request"), project_id: v.optional(uuid), reason: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))), credential_names: v.optional(v.pipe(v.array(v.string()), v.maxLength(100))), turns: v.pipe(v.array(defArchiveQuarantineTurnTarget), v.minLength(1), v.maxLength(100)) });

export const archiveQuarantineRequest = v.union([defArchiveQuarantineRequestTurnIds, defArchiveQuarantineRequestTurns]);
