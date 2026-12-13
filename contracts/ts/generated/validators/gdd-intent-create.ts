import * as v from "valibot";
import { gddPublicationDestination } from "./gdd-publication-destination.ts";
import { gitOid } from "./git-oid.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { uuid } from "./uuid.ts";

const defGddStageIntentCreateNonPublish = v.strictObject({ schema_version: v.optional(v.literal("symmetry.v2.gdd_intent_create")), task_id: uuid, mode_generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), subject_commit_oid: gitOid, contract_rev: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), check_policy_sha256: sha256Hex, bundle_revision_id: uuid, action_key: v.optional(v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9:_-]{8,256}$")))), stage: v.union([v.literal("implement"), v.literal("simplify"), v.literal("review"), v.literal("gates")]), destination: v.optional(v.nullable(gddPublicationDestination)) });
const defGddStageIntentCreatePublish = v.strictObject({ schema_version: v.optional(v.literal("symmetry.v2.gdd_intent_create")), task_id: uuid, mode_generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), subject_commit_oid: gitOid, contract_rev: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), check_policy_sha256: sha256Hex, bundle_revision_id: uuid, action_key: v.optional(v.pipe(v.string(), v.regex(new RegExp("^[A-Za-z0-9:_-]{8,256}$")))), stage: v.literal("publish"), destination: gddPublicationDestination });

export const gddIntentCreate = v.union([defGddStageIntentCreateNonPublish, defGddStageIntentCreatePublish]);
