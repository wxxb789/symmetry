import * as v from "valibot";

export const fleetPresenceState = v.strictObject({ presences: v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => Object.keys(value).length <= 1024, "maxProperties"), v.record(v.string(), v.unknown())) });
