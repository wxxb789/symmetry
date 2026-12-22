import * as v from "valibot";

export const runDriverReceipt = v.strictObject({ replayed: v.boolean(), driver_revision: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), mode_generation: v.optional(v.nullable(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)))), pausing: v.boolean(), fenced_effects: v.pipe(v.array(v.unknown()), v.maxLength(64)), abort_commands: v.pipe(v.array(v.unknown()), v.maxLength(64)), event_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), event: v.unknown() });
