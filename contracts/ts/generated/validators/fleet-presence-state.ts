import * as v from "valibot";

export const fleetPresenceState = v.strictObject({ presences: v.pipe(v.record(v.string(), v.unknown()), v.check((value) => Object.keys(value).length <= 1024, "maxProperties")) });
