import * as v from "valibot";

export const runFenceTuple = v.strictObject({ authority: v.tuple([v.pipe(v.string(), v.regex(new RegExp("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"))), v.pipe(v.number(), v.integer()), v.pipe(v.string(), v.regex(new RegExp("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"))), v.pipe(v.number(), v.integer()), v.string(), v.pipe(v.string(), v.regex(new RegExp("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")))]) });
