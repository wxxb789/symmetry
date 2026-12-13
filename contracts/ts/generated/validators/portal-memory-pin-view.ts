import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalMemoryPinView = v.strictObject({ note_id: uuid, pinned: v.boolean(), pinned_by_user_id: v.optional(v.nullable(uuid)), lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)) });
