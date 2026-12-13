import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const gddHumanGrantView = v.strictObject({ grant_id: uuid, task_id: uuid, action_key: v.pipe(v.string(), v.check((value) => [...value].length >= 8, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), provider: v.union([v.literal("github"), v.literal("azure_devops")]), destination_repo: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), target_branch: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), granted_by: v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength")) });
