import * as v from "valibot";

export const workroomCommandList = v.strictObject({ commands: v.pipe(v.array(v.unknown()), v.maxLength(256)) });
