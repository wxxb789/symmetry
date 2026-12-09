import * as v from "valibot";

const MAX_SAFE = Number.MAX_SAFE_INTEGER;

const Seq = v.pipe(v.number(), v.safeInteger(), v.minValue(1), v.maxValue(MAX_SAFE));
const Counter = v.pipe(v.number(), v.safeInteger(), v.minValue(0), v.maxValue(MAX_SAFE));
const Id = v.pipe(v.string(), v.minLength(1), v.maxLength(128));
const Timestamp = v.pipe(v.string(), v.isoTimestamp());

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

export type RoomEventKind = (typeof ROOM_EVENT_KINDS)[number];

export const ExecutionMode = v.picklist(["co_working", "gdd_auto", "pr_review_auto"]);
export type ExecutionMode = v.InferOutput<typeof ExecutionMode>;

export const DriverState = v.object({
  driver_user_id: v.nullable(Id),
  driver_revision: Counter,
  execution_mode: ExecutionMode,
  mode_generation: Counter,
});
export type DriverState = v.InferOutput<typeof DriverState>;

const Label = v.pipe(v.string(), v.maxLength(64));
const Body = v.object({ body: v.pipe(v.string(), v.maxLength(1_048_576)) });
const RedactionApplied = v.object({ target_event_id: Id, target_seq: Seq, redaction_version: v.pipe(Counter, v.minValue(1)) });
export type RedactionApplied = v.InferOutput<typeof RedactionApplied>;
const AnyPayload = v.record(v.string(), v.unknown());

/** Payload shape per room event kind; the kinds the reducer or rows interpret are typed exactly. */
const PAYLOADS: Readonly<Record<RoomEventKind, v.GenericSchema>> = {
  message: Body,
  held_draft: Body,
  thread_summary: Body,
  redaction_applied: RedactionApplied,
  driver_changed: DriverState,
  plan_updated: v.object({
    steps: v.optional(v.pipe(v.array(v.pipe(v.string(), v.maxLength(2_000))), v.maxLength(256))),
    done: v.optional(Counter),
  }),
  switch_receipt: v.object({
    from_profile: v.optional(Label),
    to_profile: v.optional(Label),
    turns_converted: v.optional(Counter),
    turns_total: v.optional(Counter),
    tools: v.optional(Counter),
  }),
  contract_updated: AnyPayload,
  relay_state: AnyPayload,
  approval_state: AnyPayload,
  system_notice: AnyPayload,
};

const RoomEventFields = v.object({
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

/** A room event whose payload matches its kind; a malformed payload rejects the whole frame. */
export const RoomEvent = v.pipe(
  RoomEventFields,
  v.check((event) => v.is(PAYLOADS[event.kind], event.payload), "payload does not match the event kind"),
);
export type RoomEvent = v.InferOutput<typeof RoomEvent>;

/** The typed payload of a (decoded) `redaction_applied` event, or null when it is malformed. */
export function redactionOf(event: RoomEvent): RedactionApplied | null {
  return event.kind === "redaction_applied" && v.is(RedactionApplied, event.payload) ? event.payload : null;
}

/** The driver state carried by a (decoded) `driver_changed` event, or null when it is malformed. */
export function driverOf(event: RoomEvent): DriverState | null {
  return event.kind === "driver_changed" && v.is(DriverState, event.payload) ? event.payload : null;
}

/** Content-free projection of a quarantined `room_events` row; keeps replay contiguous. */
export const QuarantinedTombstone = v.object({
  seq: Seq,
  kind: v.literal("quarantined_tombstone"),
  redacted_event_id: Id,
});
export type QuarantinedTombstone = v.InferOutput<typeof QuarantinedTombstone>;

export const SequencedFrame = v.union([QuarantinedTombstone, RoomEvent]);
export type SequencedFrame = v.InferOutput<typeof SequencedFrame>;

export const TurnRef = v.object({ run_id: Id, turn_id: Id });
export type TurnRef = v.InferOutput<typeof TurnRef>;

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

const AuthToken = v.pipe(v.string(), v.regex(/^[A-Za-z0-9_-]{32,128}$/));

/** An Entra authorize URL that carries what the browser needs to redeem the code itself. */
function isAuthorizeUrl(input: string): boolean {
  const url = URL.parse(input);
  return (
    url !== null &&
    url.origin === "https://login.microsoftonline.com" &&
    url.pathname.endsWith("/oauth2/v2.0/authorize") &&
    url.searchParams.has("client_id") &&
    url.searchParams.has("redirect_uri")
  );
}

/** `contracts/v2/login-start-response.schema.json`. */
export const LoginStart = v.object({
  schema_version: v.literal("symmetry.v2.login_start_response"),
  state: AuthToken,
  authorize_url: v.pipe(v.string(), v.maxLength(2048), v.check(isAuthorizeUrl, "authorize_url must be an Entra authorize URL")),
  expires_at: v.string(),
});

export const TokenResponse = v.object({ id_token: v.pipe(v.string(), v.minLength(1), v.maxLength(16_384)) });

/** `contracts/v2/auth-session.schema.json`. */
export const AuthSession = v.object({
  schema_version: v.literal("symmetry.v2.auth_session"),
  expires_at: v.string(),
  csrf_token: AuthToken,
  user: v.object({
    id: Id,
    display_name: v.pipe(v.string(), v.minLength(1), v.maxLength(200)),
    email: v.optional(v.pipe(v.string(), v.maxLength(320))),
  }),
});
export type SessionUser = v.InferOutput<typeof AuthSession>["user"];
