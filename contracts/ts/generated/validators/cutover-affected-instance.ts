import * as v from "valibot";
import { timestamp } from "./timestamp.ts";
import { uuid } from "./uuid.ts";

export const cutoverAffectedInstance = v.strictObject({ instance_id: uuid, team_id: uuid, instance_kind: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), hostname: v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")), revoked: v.boolean(), revoked_at: v.optional(v.nullable(timestamp)), reasons: v.array(v.string()) });
