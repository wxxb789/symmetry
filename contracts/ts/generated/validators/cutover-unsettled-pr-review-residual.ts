import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const cutoverUnsettledPrReviewResidual = v.strictObject({ request_id: uuid, task_id: v.optional(v.nullable(uuid)), action_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength")), state: v.union([v.literal("dispatch_admitted"), v.literal("potentially_issued"), v.literal("unknown_needs_readback")]), admitted_instance_id: v.optional(v.nullable(uuid)), assigned_poster_instance_id: v.optional(v.nullable(uuid)) });
