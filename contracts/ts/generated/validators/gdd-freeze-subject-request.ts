import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { uuid } from "./uuid.ts";

export const gddFreezeSubjectRequest = v.strictObject({ claim_id: uuid, subject_commit_oid: gitOid });
