import * as v from "valibot";
import { protocolValidators } from "@symmetry/contracts/browser";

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

const Chars = (min: number, max: number) =>
  v.pipe(
    v.string(),
    v.check((value) => {
      const length = codePointLength(value);
      return length >= min && length <= max;
    }, `length must be ${String(min)}..${String(max)} code points`),
  );

/** The generated `execution-mode` contract validator. */
export const ExecutionMode = protocolValidators["execution-mode"];
export type ExecutionMode = v.InferOutput<typeof ExecutionMode>;

/** Normalizes a raw execution mode string to the canonical contract enum. */
export function executionMode(mode: string): ExecutionMode {
  switch (mode) {
    case "gdd":
      return "gdd";
    case "trigger":
      return "trigger";
    default:
      return "interactive";
  }
}

/** The wire `RoomDriverProjection` (`user_id`/`revision`) normalized to the portal's driver view. */
export interface DriverState {
  readonly driver_user_id: string | null;
  readonly driver_revision: number;
  readonly execution_mode: ExecutionMode;
  readonly mode_generation: number;
}

interface WireDriverProjection {
  readonly user_id: string;
  readonly revision: number;
  readonly execution_mode: ExecutionMode;
  readonly mode_generation: number;
}

const normalizeDriver = (raw: WireDriverProjection | null): DriverState | null =>
  raw === null
    ? null
    : {
        driver_user_id: raw.user_id,
        driver_revision: raw.revision,
        execution_mode: raw.execution_mode,
        mode_generation: raw.mode_generation,
      };

// ---------------------------------------------------------------- generated wire models

/** The generated strict `room-event` discriminated union (11 kinds, typed payloads). */
export const RoomEvent = protocolValidators["room-event"];
export type RoomEvent = v.InferOutput<typeof RoomEvent>;
export type RoomEventKind = RoomEvent["kind"];

/** The generated `room-event-frame-payload` union (`room_event` | quarantined tombstone). */
export const SequencedFrame = protocolValidators["room-event-frame-payload"];
export type SequencedFrame = v.InferOutput<typeof SequencedFrame>;
export type QuarantinedTombstone = Extract<SequencedFrame, { kind: "quarantined_tombstone" }>;

export type RedactionApplied = Extract<RoomEvent, { kind: "redaction_applied" }>["payload"];

const wireDriverOfEvent = (event: RoomEvent, fallbackMode: ExecutionMode): DriverState | null => {
  if (event.kind !== "driver_changed") return null;
  return {
    driver_user_id: event.payload.driver_user_id,
    driver_revision: event.payload.driver_revision,
    execution_mode: event.payload.execution_mode ?? fallbackMode,
    mode_generation: event.payload.mode_generation,
  };
};

/** The typed payload of a `redaction_applied` event, or null for another event kind. */
export function redactionOf(event: RoomEvent): RedactionApplied | null {
  return event.kind === "redaction_applied" ? event.payload : null;
}

/** The driver state carried by a `driver_changed` event, or null for another event kind. */
export function driverOf(event: RoomEvent, fallbackMode: ExecutionMode = "interactive"): DriverState | null {
  return wireDriverOfEvent(event, fallbackMode);
}

/** The `switch_id` carried by switch-related events, or null. */
export function switchIdOf(event: RoomEvent): string | null {
  if (event.kind === "switch_receipt" || event.kind === "relay_state" || event.kind === "system_notice") {
    const value = event.payload.switch_id;
    return typeof value === "string" ? value : null;
  }
  return null;
}

export const RunCommand = protocolValidators["run-command"];
export type RunCommand = v.InferOutput<typeof RunCommand>;
export const RunCommandFramePayload = protocolValidators["run-command-frame-payload"];
export type RunCommandFramePayload = v.InferOutput<typeof RunCommandFramePayload>;
export const RunCommandAck = protocolValidators["run-command-ack"];
export type RunCommandAck = v.InferOutput<typeof RunCommandAck>;
export const RunTokenDelta = protocolValidators["run-token-delta"];
export type RunTokenDelta = v.InferOutput<typeof RunTokenDelta>;
export const RunTurnEnded = protocolValidators["run-turn-ended"];
export type RunTurnEnded = v.InferOutput<typeof RunTurnEnded>;
export const RunTurnStartedBroadcast = protocolValidators["run-turn-started-broadcast"];
export type RunTurnStartedBroadcast = v.InferOutput<typeof RunTurnStartedBroadcast>;

// Aliases used by the reducer / views.
export const TurnStarted = RunTurnStartedBroadcast;
export type TurnStarted = RunTurnStartedBroadcast;
export const TokenDelta = RunTokenDelta;
export type TokenDelta = RunTokenDelta;
export const TurnEnded = RunTurnEnded;
export type TurnEnded = RunTurnEnded;

// ---------------------------------------------------------------- normalized room projection & join

type RawJoinReply = v.InferOutput<(typeof protocolValidators)["workroom-join"]>;
type RawSnapshotEnvelope = Extract<RawJoinReply, { mode: "snapshot" }>;
type RawDeltaEnvelope = Extract<RawJoinReply, { mode: "delta" }>;
type RawSnapshot = RawSnapshotEnvelope["snapshot"];
type RawProjection = RawDeltaEnvelope["projection"];

export type TurnRef = RawSnapshotEnvelope["active_turns"][number];
export type PlanItem = RawProjection["plan"][number];
export type WorktreeDiffProjection = NonNullable<RawProjection["diff"]>;
export type GddStageProjection = NonNullable<RawProjection["gdd_stage"]>;
export type WorktreeClaimProjection = NonNullable<RawProjection["worktree_claim"]>;
export type LatestSwitchProjection = NonNullable<RawProjection["latest_switch"]>;
export type SwitchFidelityProjection = NonNullable<LatestSwitchProjection["fidelity"]>;
export type ContractRevisionProjection = NonNullable<RawSnapshot["contract_revision"]>;
export type ArtifactProjection = RawSnapshot["artifacts"][number];

const ApprovalPayload = v.strictObject({
  tool_name: v.optional(v.pipe(v.string(), v.check((value) => codePointLength(value) <= 128, "maxLength"))),
  tool: v.optional(v.pipe(v.string(), v.check((value) => codePointLength(value) <= 128, "maxLength"))),
  command: v.optional(v.pipe(v.string(), v.check((value) => codePointLength(value) <= 512, "maxLength"))),
  summary: v.optional(v.pipe(v.string(), v.check((value) => codePointLength(value) <= 512, "maxLength"))),
});
export type ApprovalPayloadProjection = v.InferOutput<typeof ApprovalPayload>;

/** Matches the inlined `RoomActiveRunProjection` in `workroom-join` / `room-state-updated`. */
export const ActiveRunProjection = v.strictObject({
  run_id: protocolValidators["uuid"],
  access_mode: v.union([v.literal("writer"), v.literal("readonly")]),
  agent_profile: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => codePointLength(value) <= 128, "maxLength")))),
  active_turn_id: v.optional(v.nullable(v.pipe(v.string(), v.check((value) => codePointLength(value) <= 256, "maxLength")))),
  state: Chars(1, 64),
});
export type ActiveRunProjection = v.InferOutput<typeof ActiveRunProjection>;

/** Matches the inlined `RoomPendingApprovalProjection` in `workroom-join` / `room-state-updated`. */
export const PendingApprovalProjection = v.strictObject({
  approval_id: protocolValidators["uuid"],
  run_id: protocolValidators["uuid"],
  turn_id: Chars(1, 256),
  status: Chars(1, 64),
  payload: ApprovalPayload,
  requested_at: v.optional(v.nullable(protocolValidators["timestamp"])),
});
export type PendingApprovalProjection = v.InferOutput<typeof PendingApprovalProjection>;

/** Normalized room projection stored in the workroom view. */
export interface RoomProjection {
  readonly state_version: number;
  readonly driver: DriverState | null;
  readonly worktree_claim: WorktreeClaimProjection | null;
  readonly active_runs: readonly ActiveRunProjection[];
  readonly gdd_stage: GddStageProjection | null;
  readonly plan: readonly PlanItem[];
  readonly diff: WorktreeDiffProjection | null;
  readonly pending_approvals: readonly PendingApprovalProjection[];
  readonly latest_switch: LatestSwitchProjection | null;
}

const normalizeProjection = (raw: RawProjection): RoomProjection => ({
  state_version: raw.state_version,
  driver: normalizeDriver(raw.driver),
  worktree_claim: raw.worktree_claim,
  active_runs: raw.active_runs,
  gdd_stage: raw.gdd_stage,
  plan: raw.plan,
  diff: raw.diff,
  pending_approvals: raw.pending_approvals,
  latest_switch: raw.latest_switch,
});

export interface JoinSnapshot {
  readonly mode: "snapshot";
  readonly room_seq: number;
  readonly state_version: number;
  readonly redaction_version: number;
  readonly active_turns: readonly TurnRef[];
  readonly driver: DriverState | null;
  readonly worktree_claim: WorktreeClaimProjection | null;
  readonly contract_revision: ContractRevisionProjection | null;
  readonly plan: readonly PlanItem[];
  readonly gdd_stage: GddStageProjection | null;
  readonly active_runs: readonly ActiveRunProjection[];
  readonly pending_approvals: readonly PendingApprovalProjection[];
  readonly diff: WorktreeDiffProjection | null;
  readonly artifacts: readonly ArtifactProjection[];
  readonly recent_events: readonly SequencedFrame[];
  readonly finalized_turns: readonly TurnRef[];
  readonly latest_switch: LatestSwitchProjection | null;
}

export interface JoinDelta {
  readonly mode: "delta";
  readonly room_seq: number;
  readonly state_version: number;
  readonly redaction_version: number;
  readonly active_turns: readonly TurnRef[];
  readonly events: readonly SequencedFrame[];
  readonly projection: RoomProjection;
}

export type JoinReply = JoinSnapshot | JoinDelta;

/**
 * The generated `workroom-join` schema (strict, 2.1.0) normalized into the reducer's flat
 * snapshot/delta shapes. A payload that violates the typed contract fails validation and the
 * workroom socket treats it as undecodable (requesting one authoritative snapshot replacement).
 */
export const JoinReply = v.pipe(
  protocolValidators["workroom-join"],
  v.transform((raw): JoinReply => {
    if (raw.mode === "snapshot") {
      const snapshot = raw.snapshot;
      return {
        mode: "snapshot",
        room_seq: raw.room_seq,
        state_version: raw.state_version,
        redaction_version: raw.redaction_version,
        active_turns: raw.active_turns,
        driver: normalizeDriver(snapshot.driver),
        worktree_claim: snapshot.worktree_claim,
        contract_revision: snapshot.contract_revision,
        plan: snapshot.plan,
        gdd_stage: snapshot.gdd_stage,
        active_runs: snapshot.active_runs,
        pending_approvals: snapshot.pending_approvals,
        diff: snapshot.diff,
        artifacts: snapshot.artifacts,
        recent_events: snapshot.recent_events,
        finalized_turns: snapshot.finalized_turns,
        latest_switch: snapshot.latest_switch,
      };
    }
    return {
      mode: "delta",
      room_seq: raw.room_seq,
      state_version: raw.state_version,
      redaction_version: raw.redaction_version,
      active_turns: raw.active_turns,
      events: raw.events,
      projection: normalizeProjection(raw.projection),
    };
  }),
);

// ---------------------------------------------------------------- live room state

/** The full typed `room:state_updated` carrier, normalized for the store. */
export interface RoomStateUpdate {
  readonly workroom_id: string;
  readonly room_seq: number;
  readonly state_version: number;
  readonly redaction_version: number;
  readonly driver: DriverState | null;
  readonly worktree_claim: WorktreeClaimProjection | null;
  readonly active_runs: readonly ActiveRunProjection[];
  readonly active_turns: readonly TurnRef[];
  readonly gdd_stage: GddStageProjection | null;
  readonly plan: readonly PlanItem[];
  readonly diff: WorktreeDiffProjection | null;
  readonly pending_approvals: readonly PendingApprovalProjection[];
  readonly latest_switch: LatestSwitchProjection | null;
}

export const RoomStateUpdated = v.pipe(
  protocolValidators["room-state-updated"],
  v.transform((raw): RoomStateUpdate => ({
    workroom_id: raw.workroom_id,
    room_seq: raw.room_seq,
    state_version: raw.state_version,
    redaction_version: raw.redaction_version,
    driver: normalizeDriver(raw.driver),
    worktree_claim: raw.worktree_claim,
    active_runs: raw.active_runs,
    active_turns: raw.active_turns,
    gdd_stage: raw.gdd_stage,
    plan: raw.plan,
    diff: raw.diff,
    pending_approvals: raw.pending_approvals,
    latest_switch: raw.latest_switch,
  })),
);
export type RoomStateUpdated = v.InferOutput<typeof RoomStateUpdated>;

/** `GET /api/v2/workrooms/:id/events`: generated strict page with the portal's minimal view fields. */
export const EventsPage = v.pipe(
  protocolValidators["workroom-events-page"],
  v.transform((page) => ({ events: page.events, redaction_version: page.redaction_version })),
);
export type EventsPage = v.InferOutput<typeof EventsPage>;

// ---------------------------------------------------------------- typed workroom replies / HTTP receipts

export const WorkroomMutationAck = protocolValidators["workroom-mutation-ack"];
export type WorkroomMutationAck = v.InferOutput<typeof WorkroomMutationAck>;
export const WorkroomApprovalReply = protocolValidators["workroom-approval-reply"];
export type WorkroomApprovalReply = v.InferOutput<typeof WorkroomApprovalReply>;
export const WorkroomPlanReply = protocolValidators["workroom-plan-reply"];
export type WorkroomPlanReply = v.InferOutput<typeof WorkroomPlanReply>;
export const WorkroomCommandList = protocolValidators["workroom-command-list"];
export type WorkroomCommandList = v.InferOutput<typeof WorkroomCommandList>;
export const WorkroomChunkReply = protocolValidators["workroom-chunk-reply"];
export type WorkroomChunkReply = v.InferOutput<typeof WorkroomChunkReply>;
export const WorkroomCommandAckReply = protocolValidators["workroom-command-ack-reply"];
export type WorkroomCommandAckReply = v.InferOutput<typeof WorkroomCommandAckReply>;
export const WireError = protocolValidators["wire-error"];
export type WireError = v.InferOutput<typeof WireError>;

export const DriverRequest = protocolValidators["driver-command"];
export type DriverRequest = v.InferOutput<typeof DriverRequest>;
export const PauseTakeoverRequest = protocolValidators["pause-takeover-request"];
export type PauseTakeoverRequest = v.InferOutput<typeof PauseTakeoverRequest>;
export const SwitchAgentRequest = protocolValidators["switch-agent-request"];
export type SwitchAgentRequest = v.InferOutput<typeof SwitchAgentRequest>;
export const RedactEventRequest = protocolValidators["redact-event-request"];
export type RedactEventRequest = v.InferOutput<typeof RedactEventRequest>;
export const RunDriverReceipt = protocolValidators["run-driver-receipt"];
export type RunDriverReceipt = v.InferOutput<typeof RunDriverReceipt>;
export const TaskSwitchReceipt = protocolValidators["task-switch-receipt"];
export type TaskSwitchReceipt = v.InferOutput<typeof TaskSwitchReceipt>;
export const WorkroomRedactReceipt = protocolValidators["workroom-redact-receipt"];
export type WorkroomRedactReceipt = v.InferOutput<typeof WorkroomRedactReceipt>;

/** Canonical contract error code. */
export const CommandErrorCode = protocolValidators["error-code"];
export type CommandErrorCode = v.InferOutput<typeof CommandErrorCode>;

/** Mode 3 external-effect outcomes surfaced from takeover receipts when present. */
export type TakeoverOutcome =
  | "superseded"
  | "potentially_issued"
  | "already_issued"
  | "unknown_needs_readback"
  | "aborted_before_send";

/** Transport-adapted accepted receipt fed into the reducer (from a typed channel reply or HTTP receipt). */
export interface CommandReceipt {
  readonly client_msg_id: string;
  readonly status: "accepted";
  readonly seq?: number | null;
  readonly driver?: DriverState;
  readonly outcome?: TakeoverOutcome | null;
  readonly switch_id?: string | null;
  readonly replayed?: boolean;
}

export interface CommandRejection {
  readonly client_msg_id: string;
  readonly error: CommandErrorCode;
  readonly message?: string;
}

export const WsGrant = v.object({
  token: v.pipe(v.string(), v.regex(/^sym_ws_[A-Za-z0-9_-]{8,256}\.[A-Za-z0-9_-]{16,128}$/)),
  expires_at: v.string(),
});
export type WsGrant = v.InferOutput<typeof WsGrant>;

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
