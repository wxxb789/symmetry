import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const taskArtifactPinReceipt = v.strictObject({ task_id: uuid, artifact_key: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), title: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 512, "maxLength")), kind: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), uri: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 2048, "maxLength")))), sha256: v.optional(v.nullable(v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{64}|)$"))))) });
