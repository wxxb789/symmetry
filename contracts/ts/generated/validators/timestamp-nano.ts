import * as v from "valibot";

export const timestampNano = v.pipe(v.string(), v.regex(new RegExp("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,9})?Z$")));
