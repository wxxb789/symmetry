import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalProjectRef = v.strictObject({ id: uuid, name: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 120, "maxLength")))), slug: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))) });
