import * as v from "valibot";

export const fleetPresenceDiff = v.strictObject({ joins: v.pipe(v.record(v.string(), v.unknown()), v.check((value) => Object.keys(value).length <= 1024, "maxProperties")), leaves: v.pipe(v.record(v.string(), v.unknown()), v.check((value) => Object.keys(value).length <= 1024, "maxProperties")) });
