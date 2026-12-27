import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { stopProof } from "./stop-proof.ts";

export const worktreeRelease = v.strictObject({ schema_version: v.literal("symmetry.v2.worktree_release"), local_worktree_id: sha256Hex, stop_proof: stopProof });
