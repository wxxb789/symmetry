import * as v from "valibot";
import { timestamp } from "./timestamp.ts";

export const loginStartResponse = v.strictObject({ schema_version: v.literal("symmetry.v2.login_start_response"), state: v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9_-]{32,128}$"))), authorize_url: v.pipe(v.string(), v.regex(new RegExp("^https://login[.]microsoftonline[.]com/")), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 2048, "maxLength")), expires_at: timestamp });
