import * as v from "valibot";
import { gddStageRequestView } from "./gdd-stage-request-view.ts";

export const gddPendingStageRequestsView = v.strictObject({ requests: v.pipe(v.array(gddStageRequestView), v.maxLength(200)) });
