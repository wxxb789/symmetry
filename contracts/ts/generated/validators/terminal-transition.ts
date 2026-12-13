import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defTerminalTransitionOutcomeValue = v.strictObject({ summary: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 4096, "maxLength"))), exit_code: v.optional(v.pipe(v.number(), v.integer(), v.minValue(-9007199254740991), v.maxValue(9007199254740991))), stopped_at: v.optional(timestamp) });

export const terminalTransition = v.strictObject({ schema_version: v.literal("symmetry.v2.terminal_transition"), generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), claim_id: uuid, transition_id: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9:_-]{8,128}$"))), state: v.union([v.literal("succeeded"), v.literal("failed"), v.literal("stopped")]), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), outcome: v.optional(defTerminalTransitionOutcomeValue) });
