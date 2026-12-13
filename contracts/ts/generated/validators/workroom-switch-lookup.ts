import * as v from "valibot";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomSwitchLookup = v.strictObject({ switch: v.nullable(defRecordUnknown) });
