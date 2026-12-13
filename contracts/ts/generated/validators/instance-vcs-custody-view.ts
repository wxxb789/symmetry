import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const instanceVcsCustodyView = v.strictObject({ instance_id: uuid, isolated_vcs_custody_verified: v.boolean(), isolated_vcs_provider: v.optional(v.nullable(v.string())), isolated_vcs_principal: v.optional(v.nullable(v.string())), isolated_vcs_credential_fingerprint: v.optional(v.nullable(v.string())) });
