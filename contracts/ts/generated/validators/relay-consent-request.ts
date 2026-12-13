import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const relayConsentRequest = v.strictObject({ candidate_oid: gitOid, file_manifest_sha256: sha256Hex, target_instance_id: uuid });
