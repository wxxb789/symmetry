import * as v from "valibot";

export const roomGetSwitchRequest = v.strictObject({ switch_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")) });
