import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalMemoryNoteRevisionsView = v.strictObject({ note_id: uuid, revisions: v.pipe(v.array(v.unknown()), v.maxLength(200)), has_more: v.boolean(), next_cursor: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))) });
