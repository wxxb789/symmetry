import * as v from "valibot";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const portalSessionTurnsView = v.strictObject({ session: defRecordUnknown, turns: v.pipe(v.array(v.unknown()), v.maxLength(500)), has_older: v.boolean(), has_newer: v.boolean(), window_start_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), window_end_seq: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)) });
