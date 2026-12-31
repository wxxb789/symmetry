import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalProjectRef = v.strictObject({ id: uuid, name: v.pipe(v.string(), v.check((value) => [...value].length <= 255, "maxLength")), slug: v.pipe(v.string(), v.check((value) => [...value].length <= 255, "maxLength")) });
