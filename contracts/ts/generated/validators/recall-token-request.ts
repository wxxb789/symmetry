import * as v from "valibot";

export const recallTokenRequest = v.strictObject({ schema_version: v.literal("symmetry.v2.recall_token_request"), expires_in_seconds: v.optional(v.pipe(v.number(), v.integer(), v.minValue(60), v.maxValue(43200))) });
