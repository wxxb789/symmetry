import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalProjectRef = v.strictObject({ id: uuid, name: v.optional(v.nullable(v.string())), slug: v.optional(v.nullable(v.string())) });
