import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalOwnedInstance = v.strictObject({ instance_id: uuid, hostname: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")))), os: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))), arch: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))) });
