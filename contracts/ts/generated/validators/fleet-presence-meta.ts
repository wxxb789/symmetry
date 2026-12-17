import * as v from "valibot";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const fleetPresenceMeta = v.strictObject({ metas: v.pipe(v.array(defRecordUnknown), v.maxLength(64)) });
