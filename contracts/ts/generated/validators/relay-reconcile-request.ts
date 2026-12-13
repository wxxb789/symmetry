import * as v from "valibot";

export const relayReconcileRequest = v.strictObject({ rollback_completed: v.optional(v.boolean()) });
