import * as v from "valibot";
import { sha256Hex } from "./sha256-hex.ts";

export const harnessApproval = v.strictObject({ schema_version: v.literal("symmetry.v2.harness_approval"), artifact_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 128, "maxLength")), content_sha256: sha256Hex, executable_change_acknowledged: v.boolean() });
