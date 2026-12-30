/**
 * The portal's one contract seam: every decoder for a Control response or channel payload, and the
 * types they produce. Each is a validator generated from `contracts/spec/*.tsp`; this module only
 * adds presentation refinements (safe links, normalized room projections) on top. Nothing here
 * restates a wire shape or enum.
 */
import * as v from "valibot";
import { protocolValidators } from "@symmetry/contracts/browser";
import { portalPath } from "./portal-path.ts";
import type { ErrorCode } from "./protocol.ts";

type ExecutionMode = v.InferOutput<(typeof protocolValidators)["execution-mode"]>;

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

/** The generated `room-event-frame-payload` union (`room_event` | quarantined tombstone). */
export const SequencedFrame = protocolValidators["room-event-frame-payload"];
export type SequencedFrame = v.InferOutput<typeof SequencedFrame>;
export type QuarantinedTombstone = Extract<SequencedFrame, { kind: "quarantined_tombstone" }>;

export type RedactionApplied = Extract<RoomEvent, { kind: "redaction_applied" }>["payload"];

/** The typed payload of a `redaction_applied` event, or null for another event kind. */
export function redactionOf(event: RoomEvent): RedactionApplied | null {
  return event.kind === "redaction_applied" ? event.payload : null;
}

/** The `switch_id` carried by switch-related events, or null. */
export function switchIdOf(event: RoomEvent): string | null {
  if (event.kind === "switch_receipt" || event.kind === "relay_state" || event.kind === "system_notice") {
    const value = event.payload.switch_id;
    return typeof value === "string" ? value : null;
  }
  return null;
}

export const TurnStarted = protocolValidators["run-turn-started-broadcast"];
export type TurnStarted = v.InferOutput<typeof TurnStarted>;
export const TokenDelta = protocolValidators["run-token-delta"];
export type TokenDelta = v.InferOutput<typeof TokenDelta>;
export const TurnEnded = protocolValidators["run-turn-ended"];
export type TurnEnded = v.InferOutput<typeof TurnEnded>;

/** The Phoenix V2 text frame `[join_ref, ref, topic, event, payload]`. */
export const PhoenixFrame = protocolValidators["phoenix-frame-tuple"].entries.frame;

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
export type ContractRevisionProjection = NonNullable<RawSnapshot["contract_revision"]>;
export type ArtifactProjection = RawSnapshot["artifacts"][number];

export type ActiveRunProjection = RawProjection["active_runs"][number];
export type PendingApprovalProjection = RawProjection["pending_approvals"][number];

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

export interface JoinSnapshot extends RoomProjection {
  readonly mode: "snapshot";
  readonly room_seq: number;
  readonly redaction_version: number;
  readonly active_turns: readonly TurnRef[];
  readonly contract_revision: ContractRevisionProjection | null;
  readonly artifacts: readonly ArtifactProjection[];
  readonly recent_events: readonly SequencedFrame[];
  readonly finalized_turns: readonly TurnRef[];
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

/** The generated protocol 2.2.0 `workroom-join` validator, with the snapshot flattened for the reducer. */
export const JoinReply = v.pipe(
  protocolValidators["workroom-join"],
  v.transform((raw): JoinReply => {
    if (raw.mode === "snapshot") {
      const snapshot = raw.snapshot;
      return {
        mode: "snapshot",
        room_seq: raw.room_seq,
        redaction_version: raw.redaction_version,
        active_turns: raw.active_turns,
        ...normalizeProjection({ ...snapshot, state_version: raw.state_version }),
        contract_revision: snapshot.contract_revision,
        artifacts: snapshot.artifacts,
        recent_events: snapshot.recent_events,
        finalized_turns: snapshot.finalized_turns,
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
export interface RoomStateUpdate extends RoomProjection {
  readonly workroom_id: string;
  readonly room_seq: number;
  readonly redaction_version: number;
  readonly active_turns: readonly TurnRef[];
}

export const RoomStateUpdated = v.pipe(
  protocolValidators["room-state-updated"],
  v.transform((raw): RoomStateUpdate => ({
    ...normalizeProjection(raw),
    workroom_id: raw.workroom_id,
    room_seq: raw.room_seq,
    redaction_version: raw.redaction_version,
    active_turns: raw.active_turns,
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
export const WireError = protocolValidators["wire-error"];
export type WireError = v.InferOutput<typeof WireError>;

export const PostMessageRequest = protocolValidators["post-message-request"];
export const ApproveToolRequest = protocolValidators["approve-tool-request"];
export const UpdatePlanItemRequest = protocolValidators["update-plan-item-request"];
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
  readonly outcome?: TakeoverOutcome | null;
  readonly switch_id?: string | null;
  readonly replayed?: boolean;
}

export interface CommandRejection {
  readonly client_msg_id: string;
  readonly error: ErrorCode;
  readonly message?: string;
}

/** `TokenGrant` narrowed to a browser WebSocket grant token. */
export const WsGrant = v.pipe(
  protocolValidators["token-grant"],
  v.check((grant) => /^sym_ws_[A-Za-z0-9_-]{8,256}\.[A-Za-z0-9_-]{16,128}$/.test(grant.token), "token must be a WebSocket grant"),
);
export type WsGrant = v.InferOutput<typeof WsGrant>;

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

/** `LoginStartResponse` with the portal's Entra authorize URL check. */
export const LoginStart = v.pipe(
  protocolValidators["login-start-response"],
  v.check((start) => isAuthorizeUrl(start.authorize_url), "authorize_url must be an Entra authorize URL"),
);

/** The generated `auth-session` contract validator (`contracts/spec/models/legacy/auth-session.tsp`). */
export const AuthSession = protocolValidators["auth-session"];
export type SessionUser = v.InferOutput<typeof AuthSession>["user"];

// ---------------------------------------------------------------- portal views

/** Same-origin `/portal/...` link check (P3-17). */
function isSafePortalHref(input: string): boolean {
  if (typeof window === "undefined") return input.startsWith("/portal/") && !input.includes("..") && !input.includes("\\");
  return portalPath(input) !== null;
}

export const InboxResponse = v.pipe(
  protocolValidators["portal-inbox-view"],
  v.check((inbox) => inbox.items.every((item) => isSafePortalHref(item.href)), "href must be a same-origin /portal/ path"),
);
export type InboxResponse = v.InferOutput<typeof InboxResponse>;
export type InboxItem = InboxResponse["items"][number];

export const BoardResponse = protocolValidators["portal-board-view"];
export type BoardResponse = v.InferOutput<typeof BoardResponse>;
export type BoardTask = BoardResponse["tasks"][number];

/** The states a member can set; a stored `BoardTask.state` can also be a PR-review fallback state. */
export type TaskState = v.InferOutput<(typeof protocolValidators)["update-task-state-request"]>["state"];

export const CreatedTaskResponse = protocolValidators["portal-created-task-view"];
export const TaskStateReceipt = protocolValidators["portal-task-state-view"];
export type TaskStateReceipt = v.InferOutput<typeof TaskStateReceipt>;

export const WorkroomOverview = protocolValidators["portal-workroom-overview-view"];
export type WorkroomOverview = v.InferOutput<typeof WorkroomOverview>;
export type RelayTransferPreview = WorkroomOverview["relay_transfers"][number];
export type Teammate = WorkroomOverview["teammates"][number];
export type OwnedInstanceSummary = WorkroomOverview["owned_instances"][number];

export const RelayInviteReceipt = protocolValidators["portal-relay-invite-receipt"];
export const BindWorktreeReceipt = protocolValidators["bind-worktree-receipt"];

export const SessionsResponse = protocolValidators["portal-archive-sessions-view"];
export type SessionsResponse = v.InferOutput<typeof SessionsResponse>;
export type ArchivedSession = SessionsResponse["sessions"][number];
export type SearchTurnHit = SessionsResponse["turn_hits"][number];
export type ProjectSummary = SessionsResponse["projects"][number];
export type MemberSummary = SessionsResponse["members"][number];

export const SessionTurnsResponse = protocolValidators["portal-session-turns-view"];
export type SessionTurnsResponse = v.InferOutput<typeof SessionTurnsResponse>;
export type ArchivedTurn = SessionTurnsResponse["turns"][number];

export const MemoryNotesResponse = protocolValidators["portal-memory-notes-view"];
export type MemoryNotesResponse = v.InferOutput<typeof MemoryNotesResponse>;
export type MemoryNote = MemoryNotesResponse["notes"][number];
export type MemoryRevision = MemoryNote["revisions"][number];

export const MemoryNoteRevisionsResponse = protocolValidators["portal-memory-note-revisions-view"];
export const MemoryPinReceipt = protocolValidators["portal-memory-pin-view"];

export const QuarantineReceipt = protocolValidators["archive-quarantine-receipt"];
export type QuarantineReceipt = v.InferOutput<typeof QuarantineReceipt>;

export const FleetResponse = protocolValidators["portal-fleet-view"];
export type FleetResponse = v.InferOutput<typeof FleetResponse>;
export type FleetInstance = FleetResponse["instances"][number];
export type CliCapability = FleetInstance["harnesses"][number];
export type BundleArtifact = FleetResponse["pending_approvals"][number];
export type MergeProposal = FleetResponse["merge_proposals"][number];

/** Mutation replies whose body the portal does not read. */
export const UnreadReceipt = v.record(v.string(), v.unknown());
export type UnreadReceipt = v.InferOutput<typeof UnreadReceipt>;
