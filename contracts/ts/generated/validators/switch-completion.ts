import * as v from "valibot";
import { stopProof } from "./stop-proof.ts";
import { uuid } from "./uuid.ts";

const defSwitchCompletionFidelityValueLossesValue = v.strictObject({ encrypted_thinking_stripped: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)), role_flattened: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)), aborted_partial_tool: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)), truncated_tool_output: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)), fallback_constructed_context: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)) });
const defSwitchCompletionFidelityValue = v.strictObject({ converted: v.boolean(), installed: v.boolean(), loaded: v.boolean(), resumed: v.nullable(v.boolean()), seeded_target_session_id: v.nullable(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength"))), losses: defSwitchCompletionFidelityValueLossesValue });

export const switchCompletion = v.strictObject({ schema_version: v.literal("symmetry.v2.switch_completion"), switch_id: uuid, outcome: v.union([v.literal("completed"), v.literal("aborted")]), stop_proof: stopProof, fidelity: defSwitchCompletionFidelityValue, error: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength"))) });
