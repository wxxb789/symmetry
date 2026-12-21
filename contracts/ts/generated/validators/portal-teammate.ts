import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalTeammate = v.strictObject({ id: uuid, display_name: v.pipe(v.string(), v.check((value) => [...value].length <= 120, "maxLength")), email: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")))) });
