import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const postMessageRequest = v.strictObject({ body: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32768, "maxLength")), client_msg_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), thread_id: v.optional(uuid), readonly_targets: v.optional(v.pipe(v.array(v.string()), v.maxLength(16))) });
