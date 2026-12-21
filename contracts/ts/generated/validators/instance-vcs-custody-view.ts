import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const instanceVcsCustodyView = v.strictObject({ instance_id: uuid, isolated_vcs_custody_verified: v.boolean(), isolated_vcs_provider: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))), isolated_vcs_principal: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")))), isolated_vcs_credential_fingerprint: v.optional(v.nullable(v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))))) });
