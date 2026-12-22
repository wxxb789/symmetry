import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverUnsettledGddIntentResidual = v.strictObject({ intent_id: uuid, task_id: uuid, stage: v.union([v.literal("implement"), v.literal("simplify"), v.literal("review"), v.literal("gates"), v.literal("publish")]), action_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength")), state: v.union([v.literal("dispatch_admitted"), v.literal("running"), v.literal("potentially_issued"), v.literal("unknown_needs_readback")]), admitted_instance_id: v.optional(v.nullable(uuid)), admitted_run_id: v.optional(v.nullable(uuid)) });
