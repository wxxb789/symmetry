import * as v from "valibot";

export const prReviewAdmitRequest = v.strictObject({ attempt_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))) });
