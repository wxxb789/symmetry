import * as v from "valibot";
import { gitOid } from "./git-oid.ts";
import { uuid } from "./uuid.ts";

export const gddFreezeSubjectRequest = v.strictObject({ claim_id: uuid, generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), runtime_epoch: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991)), subject_commit_oid: gitOid });
