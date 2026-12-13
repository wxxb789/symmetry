import * as v from "valibot";

export const sessionCheckinRequest = v.strictObject({ note: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength"))) });
