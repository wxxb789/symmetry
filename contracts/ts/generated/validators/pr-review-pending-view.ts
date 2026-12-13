import * as v from "valibot";
import { prReviewPendingRequest } from "./pr-review-pending-request.ts";

export const prReviewPendingView = v.strictObject({ requests: v.pipe(v.array(prReviewPendingRequest), v.maxLength(200)) });
