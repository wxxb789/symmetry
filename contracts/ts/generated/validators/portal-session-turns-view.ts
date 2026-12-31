import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defPortalCount = v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991));
const defPortalOrdinal = v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991));
const defPortalArchivedSession = v.strictObject({ session_id: uuid, native_session_id: v.string(), title: v.string(), harness_kind: v.string(), harness_version: v.nullable(v.string()), origin: v.string(), origin_kind: v.string(), git_branch: v.nullable(v.string()), head_oid: v.nullable(v.string()), outcome: v.nullable(v.string()), project_id: uuid, project_slug: v.nullable(v.string()), user_id: uuid, member_name: v.string(), turn_count: defPortalCount, incarnation_seq: defPortalOrdinal, started_at: v.nullable(timestamp), last_activity_at: v.nullable(timestamp), matching_turns: v.optional(defPortalCount), files_touched: v.array(v.string()) });
const defPortalArchivedTurn = v.strictObject({ turn_id: uuid, session_id: uuid, incarnation_seq: defPortalOrdinal, turn_seq: defPortalOrdinal, role: v.string(), model: v.nullable(v.string()), tool_name: v.nullable(v.string()), files_touched: v.array(v.string()), content_text: v.string(), is_quarantined: v.boolean(), is_imported_seed: v.boolean(), occurred_at: v.nullable(timestamp) });

export const portalSessionTurnsView = v.strictObject({ session: defPortalArchivedSession, turns: v.pipe(v.array(defPortalArchivedTurn), v.maxLength(500)), has_older: v.boolean(), has_newer: v.boolean(), window_start_seq: v.nullable(defPortalCount), window_end_seq: v.nullable(defPortalCount) });
