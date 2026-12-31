import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defPortalOrdinal = v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991));
const defPortalMemoryCitation = v.strictObject({ turn_id: uuid, session_id: uuid, incarnation_seq: defPortalOrdinal, turn_seq: defPortalOrdinal, excerpt: v.string() });
const defPortalMemoryRevision = v.strictObject({ revision_id: uuid, revision: defPortalOrdinal, title: v.string(), summary_line: v.string(), body_markdown: v.string(), authored_by_kind: v.string(), human_verified: v.boolean(), disposition: v.union([v.literal("proposed"), v.literal("approved"), v.literal("rejected"), v.literal("superseded")]), inserted_at: v.nullable(timestamp), citations: v.array(defPortalMemoryCitation) });

export const portalMemoryNoteRevisionsView = v.strictObject({ note_id: uuid, revisions: v.pipe(v.array(defPortalMemoryRevision), v.maxLength(200)), has_more: v.boolean(), next_cursor: v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))) });
