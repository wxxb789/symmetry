import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const instancePosterAuthorizationView = v.strictObject({ instance_id: uuid, dedicated_poster: v.boolean(), poster_provider: v.optional(v.nullable(v.string())), poster_actor: v.optional(v.nullable(v.string())) });
