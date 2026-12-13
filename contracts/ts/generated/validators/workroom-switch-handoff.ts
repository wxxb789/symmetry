import * as v from "valibot";
import { uuid } from "./uuid.ts";

const defRecordUnknown = v.record(v.string(), v.unknown());

export const workroomSwitchHandoff = v.strictObject({ switch_id: uuid, task_id: uuid, workroom_id: v.optional(v.nullable(uuid)), worktree_id: uuid, local_worktree_id: v.optional(v.nullable(v.string())), from_run_id: v.optional(v.nullable(uuid)), from_fence: defRecordUnknown, to_agent_profile: v.optional(v.nullable(v.string())), source_session_id: v.optional(v.nullable(v.string())), source_end_offset: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), room_seq_cut: v.optional(v.nullable(v.pipe(v.number(), v.integer()))), contract: v.optional(v.nullable(v.string())), plan: v.array(v.string()), tail_turns: v.array(v.string()), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")) });
