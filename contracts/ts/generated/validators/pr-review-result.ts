import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defPrReviewResultFindingsItemValue = v.strictObject({ path: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength")), line: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), severity: v.union([v.literal("info"), v.literal("low"), v.literal("medium"), v.literal("high"), v.literal("critical")]), body: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 4096, "maxLength")) });

export const prReviewResult = v.strictObject({ schema_version: v.literal("symmetry.v2.pr_review_result"), packet_id: uuid, summary_markdown: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 16384, "maxLength")), findings: v.pipe(v.array(defPrReviewResultFindingsItemValue), v.maxLength(100)) });
