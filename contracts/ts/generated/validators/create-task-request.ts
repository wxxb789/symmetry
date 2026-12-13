import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const createTaskRequest = v.strictObject({ title: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength")), default_agent_profile: v.optional(v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength"))), contract: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 8000, "maxLength"))), project_id: v.optional(uuid) });
