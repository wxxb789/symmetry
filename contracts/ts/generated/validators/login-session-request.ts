import * as v from "valibot";

export const loginSessionRequest = v.strictObject({ schema_version: v.literal("symmetry.v2.login_session_request"), state: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9_-]{32,128}$"))), id_token: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$")), v.check((value) => [...value].length >= 64, "minLength"), v.check((value) => [...value].length <= 16384, "maxLength")) });
