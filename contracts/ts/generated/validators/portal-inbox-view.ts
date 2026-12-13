import * as v from "valibot";
import { portalInboxCounts } from "./portal-inbox-counts.ts";
import { uuid } from "./uuid.ts";

export const portalInboxView = v.strictObject({ user_id: uuid, items: v.pipe(v.array(v.unknown()), v.maxLength(500)), counts: portalInboxCounts });
