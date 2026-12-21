import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const instancePosterAuthorizationView = v.strictObject({ instance_id: uuid, dedicated_poster: v.boolean(), poster_provider: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength")))), poster_actor: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")))) });
