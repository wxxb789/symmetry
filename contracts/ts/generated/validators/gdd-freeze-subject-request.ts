import * as v from "valibot";
import { gitOid } from "./git-oid.ts";

export const gddFreezeSubjectRequest = v.strictObject({ subject_commit_oid: gitOid });
