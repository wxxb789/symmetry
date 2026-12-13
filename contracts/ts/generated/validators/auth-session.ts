import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

const defAuthSessionUserValue = v.strictObject({ id: uuid, email: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 3, "minLength"), v.check((value) => [...value].length <= 320, "maxLength"))), display_name: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 200, "maxLength")) });

export const authSession = v.strictObject({ schema_version: v.literal("symmetry.v2.auth_session"), expires_at: timestamp, csrf_token: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9_-]{32,128}$"))), group_revalidation_required: v.optional(v.boolean()), user: defAuthSessionUserValue });
