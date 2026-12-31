import * as v from "valibot";
import { portalInboxCounts } from "./portal-inbox-counts.ts";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defPortalInboxItem = v.strictObject({ id: v.string(), kind: v.string(), title: v.string(), detail: v.string(), href: v.string(), workroom_id: v.nullable(uuid), approval_id: v.optional(uuid), run_id: v.optional(uuid), turn_id: v.optional(v.string()), can_act: v.optional(v.boolean()), severity: v.union([v.literal("attention"), v.literal("info")]), occurred_at: v.nullable(timestamp) });

export const portalInboxView = v.strictObject({ user_id: uuid, items: v.pipe(v.array(defPortalInboxItem), v.maxLength(500)), counts: portalInboxCounts });
