import * as v from "valibot";

export const retryDisposition = v.picklist(["never", "after_refresh", "backoff", "reconcile"]);
