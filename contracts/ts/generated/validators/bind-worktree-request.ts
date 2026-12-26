import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const bindWorktreeRequest = v.strictObject({ instance_id: uuid, local_worktree_id: sha256Hex, expected_driver_revision: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), client_command_id: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength"))) });
