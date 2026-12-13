import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalOwnedInstance = v.strictObject({ instance_id: uuid, hostname: v.optional(v.nullable(v.string())), os: v.optional(v.nullable(v.string())), arch: v.optional(v.nullable(v.string())) });
