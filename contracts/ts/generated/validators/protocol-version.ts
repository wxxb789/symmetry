import * as v from "valibot";

export const protocolVersion = v.pipe(v.string(), v.regex(new RegExp("^2[.][0-9]+[.][0-9]+$")));
