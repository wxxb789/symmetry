import * as v from "valibot";
import { archiveMemoryNoteSummary } from "./archive-memory-note-summary.ts";

export const archiveMemoryNoteList = v.strictObject({ notes: v.pipe(v.array(archiveMemoryNoteSummary), v.maxLength(200)) });
