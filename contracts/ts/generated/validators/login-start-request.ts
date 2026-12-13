import * as v from "valibot";

export const loginStartRequest = v.strictObject({ schema_version: v.literal("symmetry.v2.login_start_request"), code_challenge: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9_-]{43}$"))), code_challenge_method: v.literal("S256"), return_to: v.optional(v.pipe(v.string(), v.regex(new RegExp("^/([^/\\\\][^\\\\]*)?$")), v.check((value) => [...value].length <= 1024, "maxLength"))) });
