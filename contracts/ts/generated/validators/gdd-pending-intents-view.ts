import * as v from "valibot";
import { gddStageIntentView } from "./gdd-stage-intent-view.ts";

export const gddPendingIntentsView = v.strictObject({ intents: v.pipe(v.array(gddStageIntentView), v.maxLength(200)) });
