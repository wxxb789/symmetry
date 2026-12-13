import * as v from "valibot";

export const harnessTeamCredential = v.strictObject({ schema_version: v.literal("symmetry.v2.harness_team_credential"), name: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), provider_key: v.pipe(v.string(), v.regex(new RegExp("^[A-Z][A-Z0-9_]{2,63}$"))), value: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 8192, "maxLength")) });
