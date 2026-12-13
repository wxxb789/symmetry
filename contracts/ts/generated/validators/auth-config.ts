import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defAuthConfigBrowserScopesItemUnion = v.union([v.literal("openid"), v.literal("profile"), v.literal("email")]);

export const authConfig = v.strictObject({ schema_version: v.literal("symmetry.v2.auth_config"), authority_url: v.pipe(v.string(), v.regex(new RegExp("^https://login[.]microsoftonline[.]com/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/v2[.]0$")), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength")), client_id: uuid, tenant_id: uuid, browser_scopes: v.pipe(v.array(defAuthConfigBrowserScopesItemUnion), v.minLength(1), v.maxLength(3), v.check((items) => new Set(items.map((item) => JSON.stringify(item))).size === items.length, "uniqueItems")), enroll_scope: v.pipe(v.string(), v.regex(new RegExp("^api://[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/Instance[.]Enroll$")), v.check((value) => [...value].length <= 256, "maxLength")), jwks_url: v.optional(v.pipe(v.string(), v.regex(new RegExp("^https://")), v.check((value) => [...value].length <= 512, "maxLength"))) });
