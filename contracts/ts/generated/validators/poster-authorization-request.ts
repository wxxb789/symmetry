import * as v from "valibot";

export const posterAuthorizationRequest = v.strictObject({ provider: v.union([v.literal("github"), v.literal("azure_devops")]), actor: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")) });
