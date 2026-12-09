// valibot schemas for the v2 Workroom Channel, command receipts and browser auth
// wire shapes. They mirror the Draft 7 envelopes in docs/design/architecture-and-auth.md
// ("Canonical Wire Envelope Fixtures") and frontend-solid2-ui-dx.md §4 until
// `contracts/v2/` publishes the generated schemas; every external payload passes
// `scanWireJson` first (see wire-json.ts).

import * as v from "valibot";

const MAX_SAFE = Number.MAX_SAFE_INTEGER;

const Seq = v.pipe(v.number(), v.safeInteger(), v.minValue(1), v.maxValue(MAX_SAFE));
const Counter = v.pipe(v.number(), v.safeInteger(), v.minValue(0), v.maxValue(MAX_SAFE));
const Id = v.pipe(v.string(), v.minLength(1), v.maxLength(128));
const Timestamp = v.pipe(v.string(), v.isoTimestamp());
const Text = v.pipe(v.string(), v.maxLength(1_048_576));

export const ROOM_EVENT_KINDS = [
  "message",
  "held_draft",
  "redaction_applied",
  "thread_summary",
  "plan_updated",
  "contract_updated",
  "driver_changed",
  "relay_state",
  "switch_receipt",
  "approval_state",
  "system_notice",
] as const;

export const AuthorKind = v.picklist(["human", "agent", "system"]);

export const RoomEvent = v.object({
  workroom_id: Id,
  seq: Seq,
  id: Id,
  kind: v.picklist(ROOM_EVENT_KINDS),
  client_msg_id: v.optional(v.nullable(Id)),
  author_kind: AuthorKind,
  author_user_id: v.optional(v.nullable(Id)),
  author_display_name: v.optional(v.nullable(v.pipe(v.string(), v.maxLength(200)))),
  author_agent_profile: v.optional(v.nullable(v.pipe(v.string(), v.maxLength(64)))),
  relayed_from_user_id: v.optional(v.nullable(Id)),
  source_run_id: v.optional(v.nullable(Id)),
  source_turn_id: v.optional(v.nullable(Id)),
  archive_turn_id: v.optional(v.nullable(Id)),
  archive_session_id: v.optional(v.nullable(Id)),
  archive_incarnation_seq: v.optional(v.nullable(Counter)),
  archive_turn_seq: v.optional(v.nullable(Counter)),
  payload: v.record(v.string(), v.unknown()),
  occurred_at: Timestamp,
});
export type RoomEvent = v.InferOutput<typeof RoomEvent>;

/** Content-free projection of a quarantined `room_events` row; keeps replay contiguous. */
export const QuarantinedTombstone = v.object({
  seq: Seq,
  kind: v.literal("quarantined_tombstone"),
  redacted_event_id: Id,
});
export type QuarantinedTombstone = v.InferOutput<typeof QuarantinedTombstone>;

export const SequencedFrame = v.union([QuarantinedTombstone, RoomEvent]);
export type SequencedFrame = v.InferOutput<typeof SequencedFrame>;

export const MessagePayload = v.object({ body: Text });
export const RedactionAppliedPayload = v.object({
  target_event_id: Id,
  target_seq: Seq,
  redaction_version: Counter,
});
export const DriverChangedPayload = v.object({
  driver_user_id: v.nullable(Id),
  driver_revision: Counter,
  execution_mode: v.optional(v.picklist(["co_working", "gdd_auto", "pr_review_auto"])),
  mode_generation: v.optional(Counter),
});
export const SwitchReceiptPayload = v.object({
  from_profile: v.pipe(v.string(), v.maxLength(64)),
  to_profile: v.pipe(v.string(), v.maxLength(64)),
  turns_converted: Counter,
  turns_total: Counter,
  tools: Counter,
  losses: v.array(v.pipe(v.string(), v.maxLength(64))),
});

export const TurnRef = v.object({ run_id: Id, turn_id: Id });
export type TurnRef = v.InferOutput<typeof TurnRef>;

export const ExecutionMode = v.picklist(["co_working", "gdd_auto", "pr_review_auto"]);
export type ExecutionMode = v.InferOutput<typeof ExecutionMode>;

export const DriverState = v.object({
  driver_user_id: v.nullable(Id),
  driver_revision: Counter,
  execution_mode: ExecutionMode,
  mode_generation: Counter,
});
export type DriverState = v.InferOutput<typeof DriverState>;

export const JoinSnapshot = v.object({
  mode: v.literal("snapshot"),
  cut_seq: Counter,
  redaction_version: Counter,
  recent_events: v.pipe(v.array(SequencedFrame), v.maxLength(600)),
  finalized_turns: v.pipe(v.array(TurnRef), v.maxLength(2048)),
  active_turns: v.pipe(v.array(TurnRef), v.maxLength(256)),
  driver: DriverState,
  plan: v.unknown(),
  contract_rev: Counter,
  worktree_claim: v.unknown(),
  gdd_stage: v.nullable(v.pipe(v.string(), v.maxLength(64))),
});
export type JoinSnapshot = v.InferOutput<typeof JoinSnapshot>;

export const JoinDelta = v.object({
  mode: v.literal("delta"),
  cut_seq: Counter,
  redaction_version: Counter,
  active_turns: v.pipe(v.array(TurnRef), v.maxLength(256)),
  events: v.pipe(v.array(SequencedFrame), v.maxLength(500)),
});
export type JoinDelta = v.InferOutput<typeof JoinDelta>;

export const JoinReply = v.variant("mode", [JoinSnapshot, JoinDelta]);
export type JoinReply = v.InferOutput<typeof JoinReply>;

/** `GET /api/v2/workrooms/:id/events?after_seq&to_seq` gap catch-up page. */
export const EventsPage = v.object({ events: v.pipe(v.array(SequencedFrame), v.maxLength(500)) });

export const TurnStarted = v.object({ run_id: Id, turn_id: Id });
export const TokenDelta = v.object({
  run_id: Id,
  turn_id: Id,
  chunk_seq: Counter,
  text: v.pipe(v.string(), v.maxLength(65_536)),
});
export type TokenDelta = v.InferOutput<typeof TokenDelta>;
export const TurnEnded = v.object({
  run_id: Id,
  turn_id: Id,
  outcome: v.picklist(["completed", "no_reply", "aborted", "failed"]),
});

export const TakeoverOutcome = v.picklist([
  "superseded",
  "potentially_issued",
  "already_issued",
  "unknown_needs_readback",
  "aborted_before_send",
]);
export type TakeoverOutcome = v.InferOutput<typeof TakeoverOutcome>;

export const CommandReceipt = v.object({
  client_msg_id: Id,
  status: v.literal("accepted"),
  seq: v.optional(v.nullable(Seq)),
  driver: v.optional(DriverState),
  intent_outcome: v.optional(v.nullable(TakeoverOutcome)),
});
export type CommandReceipt = v.InferOutput<typeof CommandReceipt>;

export const CommandRejection = v.object({
  client_msg_id: Id,
  error: v.picklist(["driver_revision_mismatch", "stale_generation", "forbidden", "invalid"]),
  message: v.optional(v.pipe(v.string(), v.maxLength(500))),
});
export type CommandRejection = v.InferOutput<typeof CommandRejection>;

// Browser sign-in (architecture-and-auth.md §3.2).
export const LoginStart = v.object({
  authority_url: v.pipe(v.string(), v.url(), v.startsWith("https://")),
  client_id: Id,
  redirect_uri: v.pipe(v.string(), v.url()),
  state: v.pipe(v.string(), v.minLength(16), v.maxLength(256)),
  nonce: v.pipe(v.string(), v.minLength(16), v.maxLength(256)),
});
export type LoginStart = v.InferOutput<typeof LoginStart>;

export const TokenResponse = v.object({ id_token: v.pipe(v.string(), v.minLength(1), v.maxLength(16_384)) });

export const SessionUser = v.object({
  user_id: Id,
  display_name: v.pipe(v.string(), v.minLength(1), v.maxLength(200)),
  email: v.optional(v.nullable(v.pipe(v.string(), v.maxLength(320)))),
  csrf_token: v.pipe(v.string(), v.minLength(1), v.maxLength(512)),
});
export type SessionUser = v.InferOutput<typeof SessionUser>;
