import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const workroomApprovalReply = v.strictObject({ replayed: v.boolean(), approval_id: uuid, status: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), event: v.optional(v.unknown()), command: v.optional(v.unknown()) });
