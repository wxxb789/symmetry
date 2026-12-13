import * as v from "valibot";

export const portalAllowedActions = v.strictObject({ can_takeover: v.boolean(), can_switch_agent: v.boolean(), can_cancel: v.boolean(), can_update_state: v.boolean(), is_driver: v.boolean(), disabled_reason: v.union([v.literal("task_archived"), v.literal("task_done"), v.null()]) });
