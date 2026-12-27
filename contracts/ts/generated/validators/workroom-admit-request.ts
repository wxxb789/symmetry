import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const workroomAdmitRequest = v.strictObject({ claim_id: uuid, request_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), target_agent_profile: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength"))), local_worktree_id: v.optional(sha256Hex) });
