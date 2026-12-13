import * as v from "valibot";

export const threadSummarizeRequest = v.strictObject({ summary: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32768, "maxLength"))), body: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32768, "maxLength"))) });
