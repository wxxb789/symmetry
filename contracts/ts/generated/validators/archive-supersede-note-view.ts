import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const archiveSupersedeNoteView = v.strictObject({ note_id: uuid, superseded_by_note_id: uuid, lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)) });
