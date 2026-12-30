import * as v from "valibot";

export const vcsCustodyAttestationRequest = v.strictObject({ provider: v.union([v.literal("github"), v.literal("azure_devops")]), principal: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), credential_fingerprint: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), isolated_vcs_custody_verified: v.optional(v.boolean()) });
