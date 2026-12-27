import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const noLaunchStop = v.strictObject({ schema_version: v.literal("symmetry.v2.no_launch_stop"), local_worktree_id: sha256Hex, run_id: uuid, claim_id: uuid });
