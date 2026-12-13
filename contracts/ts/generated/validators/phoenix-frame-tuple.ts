import * as v from "valibot";

export const phoenixFrameTuple = v.strictObject({ frame: v.tuple([v.nullable(v.string()), v.nullable(v.string()), v.string(), v.string(), v.unknown()]) });
