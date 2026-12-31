import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";

export const vcsCustodyAttestationRequest = v.strictObject({ provider: v.union([v.literal("github"), v.literal("azure_devops")]), principal: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 255, "maxLength")), credential_fingerprint: sha256Hex, isolated_vcs_custody_verified: v.optional(v.boolean()) });
