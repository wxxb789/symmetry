import * as v from "valibot";
import { timestamp } from "./timestamp.ts";

export const tokenGrant = v.strictObject({ token: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 16384, "maxLength")), expires_at: timestamp });
