import * as v from "valibot";
import { protocolValidators } from "@symmetry/contracts/browser";

const MAX_SAFE = Number.MAX_SAFE_INTEGER;

/** The object members of a contract `unknown` field, or `null` when the value is not an object. */
const recordOrNull = (value: unknown): Record<string, unknown> | null =>
  typeof value === "object" && value !== null && !Array.isArray(value) ? (value as Record<string, unknown>) : null;

/** Unicode code points in `value` (JSON Schema `minLength`/`maxLength` units), without allocating. */
export function codePointLength(value: string): number {
  let count = value.length;
  for (let i = 0; i < value.length - 1; i += 1) {
    const c = value.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff) {
      const next = value.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        count -= 1;
        i += 1;
      }
    }
  }
  return count;
}

/** A string bounded in code points, as Draft 2020-12 counts `minLength`/`maxLength` (Control counts the same way). */
const Chars = (min: number, max: number) =>
  v.pipe(
    v.string(),
    v.check((value) => {
      const length = codePointLength(value);
      return length >= min && length <= max;
    }, `length must be ${String(min)}..${String(max)} code points`),
  );

const Seq = v.pipe(v.number(), v.safeInteger(), v.minValue(1), v.maxValue(MAX_SAFE));
const Counter = v.pipe(v.number(), v.safeInteger(), v.minValue(0), v.maxValue(MAX_SAFE));
const Id = v.pipe(v.string(), v.minLength(1), v.maxLength(128));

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

export type RoomEventKind = (typeof ROOM_EVENT_KINDS)[number];

const EXECUTION_MODE_VALUES = ["co_working", "gdd_auto", "pr_review_auto", "interactive", "gdd", "trigger"] as const;
type UiExecutionMode = "co_working" | "gdd_auto" | "pr_review_auto";

/** Control's canonical `workroom-join` enum, projected onto the UI design vocabulary. */
export function executionMode(mode: string): UiExecutionMode {
  switch (mode) {
    case "interactive":
      return "co_working";
    case "gdd":
      return "gdd_auto";
    case "trigger":
      return "pr_review_auto";
    case "gdd_auto":
    case "pr_review_auto":
      return mode;
    default:
      return "co_working";
  }
}

/**
 * Execution mode from both the UI design vocabulary (`co_working`/`gdd_auto`/`pr_review_auto`) and
 * Control's canonical `contracts/spec/models/legacy/workroom-join.tsp` enum (`interactive`/`gdd`/`trigger`).
 */
export const ExecutionMode = v.pipe(v.picklist(EXECUTION_MODE_VALUES), v.transform((mode): UiExecutionMode => executionMode(mode)));
export type ExecutionMode = UiExecutionMode;

export const DriverState = v.object({
  driver_user_id: v.nullable(Id),
  driver_revision: Counter,
  execution_mode: ExecutionMode,
  mode_generation: Counter,
});
export type DriverState = v.InferOutput<typeof DriverState>;

/** Control's `driver_changed` event payload may omit `execution_mode` on plain `take_driver` transfers. */
const DriverChangedEventPayload = v.object({
  driver_user_id: v.nullable(Id),
  driver_revision: Counter,
  execution_mode: v.optional(ExecutionMode),
  mode_generation: Counter,
});

const Label = v.pipe(v.string(), v.maxLength(64));
const BodyText = v.pipe(v.string(), v.maxLength(1_048_576));
const Body = v.object({ body: BodyText });
/** A `body` is rendered (and scanned for diffs) on every kind, so where present it is always text. */
const OptionalBody = v.optional(BodyText);
const RedactionApplied = v.object({ target_event_id: Id, target_seq: Seq, redaction_version: v.pipe(Counter, v.minValue(1)) });
export type RedactionApplied = v.InferOutput<typeof RedactionApplied>;
/** Goal 0013 notices (`agent_hop_budget_exhausted`) carry a code and its targets instead of a body. */
const StructuredNotice = v.object({ notice: Label, skipped_targets: v.optional(v.array(v.string())), body: OptionalBody });

/** Payload shape per room event kind: every field the client reads is typed; unread fields pass through. */
const PAYLOADS: Readonly<Record<RoomEventKind, v.GenericSchema>> = {
  message: Body,
  held_draft: Body,
  thread_summary: Body,
  system_notice: v.union([Body, StructuredNotice]),
  redaction_applied: RedactionApplied,
  driver_changed: DriverChangedEventPayload,
  plan_updated: v.object({
    items: v.optional(
      v.pipe(
        v.array(
          v.object({
            item_key: v.pipe(v.string(), v.minLength(1), v.maxLength(256)),
            title: v.pipe(v.string(), v.maxLength(2_000)),
            state: v.picklist(["pending", "in_progress", "done", "blocked"]),
            ordinal: v.optional(Counter),
          }),
        ),
        v.maxLength(256),
      ),
    ),
    steps: v.optional(v.pipe(v.array(v.pipe(v.string(), v.maxLength(2_000))), v.maxLength(256))),
    done: v.optional(Counter),
    body: OptionalBody,
  }),
  switch_receipt: v.object({
    switch_id: v.optional(Id),
    worktree_id: v.optional(Id),
    from_run_id: v.optional(Id),
    resumed_run_id: v.optional(Id),
    resumed_turn_id: v.optional(v.pipe(v.string(), v.maxLength(256))),
    observed_native_session_id: v.optional(v.nullable(v.pipe(v.string(), v.maxLength(256)))),
    to_agent_profile: v.optional(Label),
    stop_proof: v.optional(v.record(v.string(), v.unknown())),
    fidelity: v.optional(
      v.object({
        converted: v.boolean(),
        installed: v.boolean(),
        loaded: v.boolean(),
        resumed: v.optional(v.nullable(v.boolean())),
        seeded_target_session_id: v.optional(v.nullable(v.pipe(v.string(), v.maxLength(256)))),
        observed_native_session_id: v.optional(v.nullable(v.pipe(v.string(), v.maxLength(256)))),
        losses: v.optional(v.array(v.pipe(v.string(), v.maxLength(128)))),
      }),
    ),
    from_profile: v.optional(Label),
    to_profile: v.optional(Label),
    turns_converted: v.optional(Counter),
    turns_total: v.optional(Counter),
    tools: v.optional(Counter),
    converted: v.optional(v.boolean()),
    installed: v.optional(v.boolean()),
    loaded: v.optional(v.boolean()),
    resumed: v.optional(v.nullable(v.boolean())),
    losses: v.optional(v.union([v.array(v.pipe(v.string(), v.maxLength(128))), v.record(v.string(), v.unknown())])),
    body: OptionalBody,
  }),
  contract_updated: v.object({ contract_rev: v.optional(Counter), summary: v.optional(v.pipe(v.string(), v.maxLength(2_000))), body: OptionalBody }),
  relay_state: v.object({
    relay_kind: v.optional(Label),
    state: v.optional(Label),
    relayed_from_user_id: v.optional(v.nullable(Id)),
    invited_user_id: v.optional(v.nullable(Id)),
    invited_display_name: v.optional(v.nullable(Chars(0, 200))),
    target_agent_profile: v.optional(v.nullable(Label)),
    body: OptionalBody,
  }),
  approval_state: v.object({
    approval_id: v.optional(Id),
    approval_request_id: v.optional(Id),
    run_id: v.optional(Id),
    turn_id: v.optional(v.pipe(v.string(), v.maxLength(256))),
    status: v.optional(Label),
    tool: v.optional(v.pipe(v.string(), v.maxLength(128))),
    tool_name: v.optional(v.pipe(v.string(), v.maxLength(128))),
    command: v.optional(v.pipe(v.string(), v.maxLength(512))),
    summary: v.optional(v.pipe(v.string(), v.maxLength(512))),
    body: OptionalBody,
  }),
};

/**
 * A decoded room event is exactly the generated `room-event` contract validator
 * (`contracts/spec/models/legacy/room-event.tsp`), plus one portal-only display field the
 * server never sends and the decoder therefore never fills in.
 */
export type RoomEvent = v.InferOutput<(typeof protocolValidators)["room-event"]> & {
  readonly author_display_name?: string | null;
  readonly relayed_from_user_id?: string | null;
};

/** A room event whose payload matches its kind: a malformed payload rejects the whole frame. */
export const RoomEvent = v.pipe(
  protocolValidators["room-event"],
  v.check((event) => v.is(PAYLOADS[event.kind], event.payload), "payload does not match the event kind"),
);

/** The typed payload of a (decoded) `redaction_applied` event, or null when it is malformed. */
export function redactionOf(event: RoomEvent): RedactionApplied | null {
  return event.kind === "redaction_applied" && v.is(RedactionApplied, event.payload) ? event.payload : null;
}

/** The driver state carried by a (decoded) `driver_changed` event, or null when it is malformed. */
export function driverOf(event: RoomEvent, fallbackMode: ExecutionMode = "co_working"): DriverState | null {
  if (event.kind !== "driver_changed") return null;
  const parsed = v.safeParse(DriverChangedEventPayload, event.payload);
  if (!parsed.success) return null;
  return {
    driver_user_id: parsed.output.driver_user_id,
    driver_revision: parsed.output.driver_revision,
    execution_mode: parsed.output.execution_mode ?? fallbackMode,
    mode_generation: parsed.output.mode_generation,
  };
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

export const PlanItem = v.object({
  item_key: v.pipe(v.string(), v.minLength(1), v.maxLength(256)),
  title: v.pipe(v.string(), v.maxLength(2_000)),
  state: v.picklist(["pending", "in_progress", "done", "blocked"]),
  ordinal: v.optional(Counter),
});
export type PlanItem = v.InferOutput<typeof PlanItem>;

export const WorktreeDiffProjection = v.object({
  branch: v.optional(v.string()),
  head: v.optional(v.string()),
  dirty: v.optional(v.boolean()),
  changed_paths: v.optional(Counter),
  reported_at: v.optional(v.nullable(v.string())),
  diff_stat: v.optional(v.nullable(v.string())),
  patch_preview: v.optional(v.nullable(v.string())),
});
export type WorktreeDiffProjection = v.InferOutput<typeof WorktreeDiffProjection>;

export const GddStageProjection = v.object({
  stage: v.pipe(v.string(), v.maxLength(64)),
  state: v.string(),
  mode_generation: Counter,
  subject_commit_oid: v.optional(v.nullable(v.string())),
});
export type GddStageProjection = v.InferOutput<typeof GddStageProjection>;

export const ActiveRunProjection = v.object({
  run_id: Id,
  access_mode: v.picklist(["writer", "readonly"]),
  agent_profile: v.optional(v.nullable(v.string())),
  active_turn_id: v.optional(v.nullable(v.string())),
  state: v.string(),
});
export type ActiveRunProjection = v.InferOutput<typeof ActiveRunProjection>;

export const PendingApprovalProjection = v.object({
  approval_id: Id,
  run_id: Id,
  turn_id: v.pipe(v.string(), v.maxLength(256)),
  status: v.string(),
  payload: v.record(v.string(), v.unknown()),
  requested_at: v.optional(v.nullable(v.string())),
});
export type PendingApprovalProjection = v.InferOutput<typeof PendingApprovalProjection>;

/** Durable latest switch handoff record projected on join and `room:state_updated` (P1-05). */
export const LatestSwitchProjection = v.object({
  switch_id: Id,
  from_run_id: v.optional(v.nullable(Id)),
  to_agent_profile: v.optional(v.nullable(v.string())),
  state: v.picklist(["pending", "stop_proven", "completed", "aborted", "superseded"]),
  fidelity: v.optional(v.nullable(v.record(v.string(), v.unknown()))),
  error: v.optional(v.nullable(v.string())),
  updated_at: v.optional(v.nullable(v.string())),
});
export type LatestSwitchProjection = v.InferOutput<typeof LatestSwitchProjection>;

/** `room:get_switch` reply: the exact durable handoff for one tracked `switch_id` (P1-05). */
export const SwitchReadback = v.object({ switch: v.nullable(LatestSwitchProjection) });

export const RoomDiffUpdated = v.object({
  projection_version: v.optional(Counter),
  branch: v.optional(v.string()),
  head: v.optional(v.string()),
  dirty: v.optional(v.boolean()),
  changed_paths: v.optional(Counter),
  reported_at: v.optional(v.nullable(v.string())),
  diff_stat: v.optional(v.nullable(v.string())),
  patch_preview: v.optional(v.nullable(v.string())),
  diff: v.optional(v.nullable(WorktreeDiffProjection)),
});
export type RoomDiffUpdated = v.InferOutput<typeof RoomDiffUpdated>;

/** Live room projection update pushed over `workroom:<id>` (`room:state_updated`, P1-05, P2-02). */
export const RoomStateUpdated = v.object({
  workroom_id: v.optional(Id),
  cut_seq: v.optional(Counter),
  projection_version: v.optional(Counter),
  worktree_claim: v.optional(v.unknown()),
  active_runs: v.optional(v.array(ActiveRunProjection)),
  active_turns: v.optional(v.array(TurnRef)),
  gdd_stage: v.optional(v.nullable(GddStageProjection)),
  plan: v.optional(v.unknown()),
  diff: v.optional(v.nullable(WorktreeDiffProjection)),
  pending_approvals: v.optional(v.array(PendingApprovalProjection)),
  latest_switch: v.optional(v.nullable(LatestSwitchProjection)),
});
export type RoomStateUpdated = v.InferOutput<typeof RoomStateUpdated>;

export const RoomProjection = v.object({
  projection_version: Counter,
  worktree_claim: v.unknown(),
  active_runs: v.array(ActiveRunProjection),
  gdd_stage: v.nullable(GddStageProjection),
  plan: v.unknown(),
  diff: v.optional(v.nullable(WorktreeDiffProjection)),
  pending_approvals: v.array(PendingApprovalProjection),
  latest_switch: v.optional(v.nullable(LatestSwitchProjection)),
});
export type RoomProjection = v.InferOutput<typeof RoomProjection>;

export const JoinSnapshot = v.object({
  mode: v.literal("snapshot"),
  cut_seq: Counter,
  redaction_version: Counter,
  recent_events: v.pipe(v.array(SequencedFrame), v.maxLength(600)),
  finalized_turns: v.pipe(v.array(TurnRef), v.maxLength(2048)),
  active_turns: v.pipe(v.array(TurnRef), v.maxLength(256)),
  driver: v.nullable(DriverState),
  plan: v.unknown(),
  contract_rev: Counter,
  worktree_claim: v.unknown(),
  gdd_stage: v.nullable(v.pipe(v.string(), v.maxLength(64))),
  gdd_stage_detail: v.optional(v.nullable(GddStageProjection)),
  diff: v.optional(v.nullable(WorktreeDiffProjection)),
  active_runs: v.optional(v.array(ActiveRunProjection)),
  pending_approvals: v.optional(v.array(PendingApprovalProjection)),
  latest_switch: v.optional(v.nullable(LatestSwitchProjection)),
  projection_version: v.optional(Counter),
});
export type JoinSnapshot = v.InferOutput<typeof JoinSnapshot>;

/**
 * The canonical `workroom-join` snapshot, validated by the generated contract validator and
 * projected into the portal's `JoinSnapshot` view. A delta envelope fails here so the union
 * tries `JoinDelta` next.
 */
const CanonicalJoinSnapshot = v.pipe(v.unknown(), v.rawTransform(({ dataset, addIssue, NEVER }): JoinSnapshot => {
  const parsed = v.safeParse(protocolValidators["workroom-join"], dataset.value);
  if (!parsed.success || parsed.output.mode !== "snapshot") {
    addIssue({ message: "expected the contract workroom_join snapshot envelope" });
    return NEVER;
  }
  const raw = parsed.output;
  return {
    mode: "snapshot",
    cut_seq: raw.cut_seq,
    redaction_version: raw.redaction_version,
    recent_events: raw.snapshot.recent_events,
    finalized_turns: raw.snapshot.finalized_turns,
    active_turns: raw.active_turns,
    driver:
      raw.snapshot.driver === null
        ? null
        : {
            driver_user_id: raw.snapshot.driver.user_id,
            driver_revision: raw.snapshot.driver.revision,
            execution_mode: executionMode(raw.snapshot.driver.execution_mode),
            mode_generation: raw.snapshot.driver.mode_generation,
          },
    plan: raw.snapshot.plan,
    contract_rev: raw.snapshot.contract_revision?.revision ?? 0,
    worktree_claim: raw.snapshot.worktree_claim,
    gdd_stage: raw.snapshot.gdd_stage?.stage ?? null,
    gdd_stage_detail: raw.snapshot.gdd_stage,
    diff: raw.snapshot.diff ?? null,
    active_runs: raw.snapshot.active_runs ?? [],
    pending_approvals: raw.snapshot.pending_approvals ?? [],
    ...(raw.snapshot.latest_switch === undefined
      ? {}
      : {
          latest_switch:
            raw.snapshot.latest_switch === null
              ? null
              : { ...raw.snapshot.latest_switch, fidelity: recordOrNull(raw.snapshot.latest_switch.fidelity) },
        }),
    ...(raw.snapshot.projection_version === undefined ? {} : { projection_version: raw.snapshot.projection_version }),
  };
}));

export const JoinDelta = v.object({
  mode: v.literal("delta"),
  cut_seq: Counter,
  redaction_version: Counter,
  active_turns: v.pipe(v.array(TurnRef), v.maxLength(256)),
  events: v.pipe(v.array(SequencedFrame), v.maxLength(500)),
  projection: v.optional(RoomProjection),
});
export type JoinDelta = v.InferOutput<typeof JoinDelta>;

export const JoinReply = v.union([CanonicalJoinSnapshot, JoinDelta]);
export type JoinReply = v.InferOutput<typeof JoinReply>;

/**
 * `GET /api/v2/workrooms/:id/events?after_seq&to_seq` page (gap catch-up and history), with the room's
 * `redaction_version` at the read: a page served under an older version may predate a quarantine.
 */
export const EventsPage = v.object({ events: v.pipe(v.array(SequencedFrame), v.maxLength(500)), redaction_version: Counter });
export type EventsPage = v.InferOutput<typeof EventsPage>;

export const TurnStarted = v.object({ run_id: Id, turn_id: Id, projection_version: v.optional(Counter) });
export type TurnStarted = v.InferOutput<typeof TurnStarted>;
export const TokenDelta = v.object({
  run_id: Id,
  turn_id: Id,
  chunk_seq: Seq,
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

export const WsGrant = v.object({
  token: v.pipe(v.string(), v.regex(/^sym_ws_[A-Za-z0-9_-]{8,256}\.[A-Za-z0-9_-]{16,128}$/)),
  expires_at: v.string(),
});
export type WsGrant = v.InferOutput<typeof WsGrant>;

export const CommandReceipt = v.object({
  client_msg_id: Id,
  status: v.literal("accepted"),
  seq: v.optional(v.nullable(Seq)),
  driver: v.optional(DriverState),
  intent_outcome: v.optional(v.nullable(TakeoverOutcome)),
  switch_id: v.optional(v.nullable(Id)),
  /** Control replayed a stored receipt for a same-id retry; later progress may have been missed. */
  replayed: v.optional(v.boolean()),
});
export type CommandReceipt = v.InferOutput<typeof CommandReceipt>;

/** The closed Error Catalog compiled from `contracts/spec/errors.tsp`. */
export const CommandErrorCode = protocolValidators["error-code"];
export type CommandErrorCode = v.InferOutput<typeof CommandErrorCode>;

export const CommandRejection = v.object({
  client_msg_id: Id,
  error: CommandErrorCode,
  message: v.optional(v.pipe(v.string(), v.maxLength(500))),
});
export type CommandRejection = v.InferOutput<typeof CommandRejection>;

/** Canonical Control channel replies for `post_message`, `take_driver`, `pause_takeover`, `approve_tool`, `switch_agent`. */
export const ChannelPostAck = v.object({
  seq: v.optional(v.nullable(Seq)),
  event_id: v.optional(v.nullable(Id)),
  client_msg_id: v.optional(v.nullable(Id)),
  replayed: v.optional(v.boolean()),
});

export const ChannelMutationAck = v.object({
  driver_revision: v.optional(Seq),
  mode_generation: v.optional(Seq),
  event_seq: v.optional(v.nullable(Seq)),
  event: v.optional(v.nullable(v.unknown())),
  switch_id: v.optional(Id),
  approval_id: v.optional(Id),
  state: v.optional(v.string()),
  status: v.optional(v.string()),
  replayed: v.optional(v.boolean()),
  intent_outcome: v.optional(v.nullable(TakeoverOutcome)),
});

export const ChannelErrorReply = v.object({
  client_msg_id: v.optional(Id),
  error: CommandErrorCode,
  message: v.optional(v.pipe(v.string(), v.maxLength(500))),
});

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

/** The generated `auth-session` contract validator (`contracts/spec/models/legacy/auth-session.tsp`). */
export const AuthSession = protocolValidators["auth-session"];
export type SessionUser = v.InferOutput<typeof AuthSession>["user"];
