import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const workroomRelayReserveReceipt = v.strictObject({ transfer_id: uuid, state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), replayed: v.boolean(), target_worktree_id: v.optional(v.nullable(uuid)) });
