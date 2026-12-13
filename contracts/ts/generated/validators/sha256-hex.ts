import * as v from "valibot";

export const sha256Hex = v.pipe(v.string(), v.regex(new RegExp("^[0-9a-f]{64}$")));
