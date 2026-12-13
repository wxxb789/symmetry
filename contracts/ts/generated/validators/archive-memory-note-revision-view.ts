import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const archiveMemoryNoteRevisionView = v.strictObject({ note_id: uuid, revision_id: uuid, revision: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647))), disposition: v.optional(v.union([v.literal("approved"), v.literal("rejected")])), state: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength"))), lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)) });
