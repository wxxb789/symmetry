import * as v from "valibot";
import { harnessKind } from "./harness-kind.ts";
import { uuid } from "./uuid.ts";

const defArchiveIngestResponseSessionsItemValueTurnsItemValue = v.strictObject({ turn_id: uuid, source_incarnation_seq: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(2147483647)), incarnation_seq: v.pipe(v.number(), v.integer(), v.minValue(1)), turn_seq: v.pipe(v.number(), v.integer(), v.minValue(1)), replayed: v.boolean() });
const defArchiveIngestResponseSessionsItemValue = v.strictObject({ session_id: uuid, harness_kind: harnessKind, native_session_id: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 256, "maxLength")), incarnation_seq: v.pipe(v.number(), v.integer(), v.minValue(1)), turns: v.array(defArchiveIngestResponseSessionsItemValueTurnsItemValue) });

export const archiveIngestResponse = v.strictObject({ schema_version: v.literal("symmetry.v2.archive_ingest_response"), batch_id: uuid, replayed: v.optional(v.boolean()), sessions: v.array(defArchiveIngestResponseSessionsItemValue) });
