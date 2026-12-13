import * as v from "valibot";

export const portalArchiveSessionsView = v.strictObject({ mode: v.nullable(v.string()), query: v.nullable(v.string()), projects: v.pipe(v.array(v.unknown()), v.maxLength(200)), members: v.pipe(v.array(v.unknown()), v.maxLength(200)), sessions: v.pipe(v.array(v.unknown()), v.maxLength(200)), turn_hits: v.pipe(v.array(v.unknown()), v.maxLength(200)), has_more: v.boolean(), next_cursor: v.optional(v.nullable(v.string())), turns_has_more: v.boolean(), turns_next_cursor: v.optional(v.nullable(v.string())) });
