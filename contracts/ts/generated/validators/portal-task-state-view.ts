import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalTaskStateView = v.strictObject({ id: uuid, state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)) });
