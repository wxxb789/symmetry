import * as v from "valibot";
import { errorCode } from "./error-code.ts";
import { retryDisposition } from "./retry-disposition.ts";
import { uuid } from "./uuid.ts";

const defRecordString = v.record(v.string(), v.string());
const defWireErrorContext = v.strictObject({ run_id: v.optional(uuid), parameter: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 128, "maxLength"))), code: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 256, "maxLength"))), expected: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))), received: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))), class: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))), current_room_seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), expected_chunk_seq: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))), field_errors: v.optional(defRecordString) });

export const wireError = v.strictObject({ error: errorCode, retry: retryDisposition, detail: v.optional(v.pipe(v.string(), v.check((value) => [...value].length <= 4096, "maxLength"))), context: v.optional(defWireErrorContext) });
