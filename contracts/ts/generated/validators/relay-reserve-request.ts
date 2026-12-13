import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const relayReserveRequest = v.strictObject({ target_worktree_id: uuid });
