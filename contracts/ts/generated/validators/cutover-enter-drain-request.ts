import * as v from "valibot";

export const cutoverEnterDrainRequest = v.strictObject({ reason: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 512, "maxLength"))) });
