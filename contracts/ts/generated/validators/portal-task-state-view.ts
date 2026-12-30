import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalTaskStateView = v.strictObject({ id: uuid, state: v.union([v.literal("open"), v.literal("in_progress"), v.literal("in_review"), v.literal("blocked"), v.literal("done"), v.literal("archived")]), lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)) });
