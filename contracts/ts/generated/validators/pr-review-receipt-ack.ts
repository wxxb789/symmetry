import * as v from "valibot";

export const prReviewReceiptAck = v.strictObject({ kind: v.literal("pr_review_poster"), id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), outcome: v.union([v.literal("accepted"), v.literal("replayed")]) });
