import * as v from "valibot";
import { errorCode } from "./error-code.ts";
import { retryDisposition } from "./retry-disposition.ts";

export const wireError = v.strictObject({ error: errorCode, retry: retryDisposition, detail: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 4096, "maxLength"))), context: v.optional(v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), v.check((value) => Object.keys(value).length <= 32, "maxProperties"), v.record(v.string(), v.unknown()))) });
