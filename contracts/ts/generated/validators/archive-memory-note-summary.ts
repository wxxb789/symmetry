import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const archiveMemoryNoteSummary = v.strictObject({ note_id: uuid, slug: v.nullable(v.string()), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), category: v.nullable(v.string()), revision_id: uuid, disposition: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), title: v.nullable(v.string()), summary_line: v.nullable(v.string()) });
