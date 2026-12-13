import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const relayInviteRequest = v.strictObject({ target_user_id: uuid, note: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 1000, "maxLength"))), client_command_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength"))) });
