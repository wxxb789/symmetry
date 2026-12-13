import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const relayCompleteRequest = v.strictObject({ verified_candidate_oid: gitOid, target_worktree_id: uuid, verified_manifest_sha256: sha256Hex });
