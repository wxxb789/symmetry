import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defPortalOrdinal = v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991));
const defPortalCount = v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991));
const defPortalMemoryCitation = v.strictObject({ turn_id: uuid, session_id: uuid, incarnation_seq: defPortalOrdinal, turn_seq: defPortalOrdinal, excerpt: v.string() });
const defPortalMemoryRevision = v.strictObject({ revision_id: uuid, revision: defPortalOrdinal, title: v.string(), summary_line: v.string(), body_markdown: v.string(), authored_by_kind: v.string(), human_verified: v.boolean(), disposition: v.union([v.literal("proposed"), v.literal("approved"), v.literal("rejected"), v.literal("superseded")]), inserted_at: v.nullable(timestamp), citations: v.array(defPortalMemoryCitation) });
const defPortalMemoryNote = v.strictObject({ note_id: uuid, project_id: uuid, slug: v.string(), category: v.string(), state: v.string(), lock_version: defPortalOrdinal, pinned: v.boolean(), pinned_by_user_id: v.nullable(uuid), superseded_by_note_id: v.nullable(uuid), updated_at: v.nullable(timestamp), revision_count: defPortalCount, current_revision: v.nullable(defPortalMemoryRevision), pending_proposals: v.array(defPortalMemoryRevision), revisions: v.array(defPortalMemoryRevision) });

export const portalMemoryNotesView = v.strictObject({ notes: v.pipe(v.array(defPortalMemoryNote), v.maxLength(200)), has_more: v.boolean(), next_cursor: v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))) });
