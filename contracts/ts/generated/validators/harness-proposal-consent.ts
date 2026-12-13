import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

export const harnessProposalConsent = v.strictObject({ schema_version: v.literal("symmetry.v2.harness_proposal_consent"), consent: v.literal(true), instance_id: uuid, proposal_sha256: sha256Hex });
