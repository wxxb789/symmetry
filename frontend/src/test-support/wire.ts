/**
 * Contract-valid Workroom wire payloads. Every builder parses its result with the generated validator, so a
 * payload that drifts from `contracts/spec` fails where it is built. `wire*` builders return what Control
 * sends; the others return the decoded form the reducer consumes.
 */
import * as v from "valibot";
import { protocolValidators } from "@symmetry/contracts/browser";
import {
  JoinReply,
  RoomStateUpdated,
  type JoinDelta,
  type JoinSnapshot,
  type QuarantinedTombstone,
  type RoomEvent,
  type SequencedFrame,
  type TurnRef,
} from "../lib/contract.ts";
import { FIXTURE_WORKROOM, FIXTURE_WRITER_RUN, fixtureEventId } from "../workroom/fixture-data.ts";

export const WORKROOM_ID = FIXTURE_WORKROOM;
export const RUN_ID = FIXTURE_WRITER_RUN;
export const TURN: TurnRef = { run_id: RUN_ID, turn_id: "t1" };
export const AT = "2026-12-10T10:00:00Z";

/** A deterministic UUIDv7-shaped id. */
export const uuid = (n: number): string => `0193ad20-0000-7000-8000-${n.toString(16).padStart(12, "0")}`;
export const USER_ID = uuid(1);
/** The signed-in operator of tests: `USER_ID` drives every built room unless a builder is told otherwise. */
export const USER = { id: USER_ID, display_name: "Han" };
export const OTHER_USER_ID = uuid(2);
export const TASK_ID = uuid(3);

type Validators = typeof protocolValidators;
export type Wire<K extends keyof Validators> = v.InferOutput<Validators[K]>;

/** Asserts `value` against the generated validator `name` and returns it unchanged. */
export function contract<K extends keyof Validators>(name: K, value: Wire<K>): Wire<K> {
  const schema: v.GenericSchema = protocolValidators[name];
  v.assert(schema, value);
  return value;
}

type EventKind = RoomEvent["kind"];
type EventOf<K extends EventKind> = Extract<RoomEvent, { kind: K }>;
export type EventOverrides = Partial<Omit<RoomEvent, "seq" | "kind" | "payload">>;

/** Any room event at `seq`; system-authored unless overridden. */
export function roomEvent<K extends EventKind>(seq: number, kind: K, payload: EventOf<K>["payload"], overrides: EventOverrides = {}): EventOf<K> {
  const event = {
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM_ID,
    seq,
    id: fixtureEventId(seq),
    occurred_at: AT,
    author_kind: "system",
    ...overrides,
    kind,
    payload,
  };
  return contract("room-event", event as Wire<"room-event">) as EventOf<K>;
}

export const message = (seq: number, body = `body ${String(seq)}`, overrides: EventOverrides = {}): EventOf<"message"> =>
  roomEvent(seq, "message", { body }, { author_kind: "user", author_user_id: USER_ID, ...overrides });

/** Messages with seq `from`..`to` inclusive. */
export const messages = (from: number, to: number): EventOf<"message">[] =>
  Array.from({ length: Math.max(0, to - from + 1) }, (_, index) => message(from + index));

export function tombstone(seq: number, redactedSeq: number): QuarantinedTombstone {
  const frame = { seq, id: fixtureEventId(seq), kind: "quarantined_tombstone" as const, redacted_event_id: fixtureEventId(redactedSeq), occurred_at: AT };
  return contract("room-event-frame-payload", frame) as QuarantinedTombstone;
}

type SnapshotEnvelope = Extract<Wire<"workroom-join">, { mode: "snapshot" }>;
type DeltaEnvelope = Extract<Wire<"workroom-join">, { mode: "delta" }>;
type WireProjection = DeltaEnvelope["projection"];

export interface RoomOptions extends Partial<Omit<WireProjection, "state_version">> {
  readonly roomSeq?: number;
  readonly stateVersion?: number;
  readonly redactionVersion?: number;
  readonly activeTurns?: readonly TurnRef[];
}

function parts(options: RoomOptions) {
  const { roomSeq = 0, stateVersion = 1, redactionVersion = 0, activeTurns = [], ...projection } = options;
  return {
    head: { room_seq: roomSeq, state_version: stateVersion, redaction_version: redactionVersion, active_turns: [...activeTurns] },
    projection: {
      driver: { user_id: USER_ID, revision: 1, execution_mode: "interactive" as const, mode_generation: 1 },
      worktree_claim: null,
      active_runs: [],
      gdd_stage: null,
      plan: [],
      diff: null,
      pending_approvals: [],
      latest_switch: null,
      ...projection,
    },
  };
}

export interface SnapshotOptions extends RoomOptions {
  /** Defaults to messages up to `roomSeq` (at most 100). */
  readonly events?: readonly SequencedFrame[];
  readonly finalizedTurns?: readonly TurnRef[];
  readonly contractRevision?: SnapshotEnvelope["snapshot"]["contract_revision"];
  readonly artifacts?: SnapshotEnvelope["snapshot"]["artifacts"];
}

export function wireSnapshot(options: SnapshotOptions = {}): SnapshotEnvelope {
  const { events, finalizedTurns = [], contractRevision = null, artifacts = [], ...room } = options;
  const { head, projection } = parts(room);
  return contract("workroom-join", {
    schema_version: "symmetry.v2.workroom_join",
    mode: "snapshot",
    workroom_id: WORKROOM_ID,
    ...head,
    snapshot: {
      ...projection,
      contract_revision: contractRevision,
      artifacts,
      recent_events: [...(events ?? messages(Math.max(1, head.room_seq - 99), head.room_seq))],
      finalized_turns: [...finalizedTurns],
    },
  }) as SnapshotEnvelope;
}

export function wireDelta(options: RoomOptions & { readonly events?: readonly SequencedFrame[] } = {}): DeltaEnvelope {
  const { events = [], ...room } = options;
  const { head, projection } = parts(room);
  return contract("workroom-join", {
    schema_version: "symmetry.v2.workroom_join",
    mode: "delta",
    workroom_id: WORKROOM_ID,
    ...head,
    events: [...events],
    projection: { state_version: head.state_version, ...projection },
  }) as DeltaEnvelope;
}

/** The `room:state_updated` carrier. */
export function wireStateUpdate(options: RoomOptions = {}): Wire<"room-state-updated"> {
  const { head, projection } = parts(options);
  return contract("room-state-updated", { workroom_id: WORKROOM_ID, ...head, ...projection });
}

export const snapshot = (options: SnapshotOptions = {}): JoinSnapshot => v.parse(JoinReply, wireSnapshot(options)) as JoinSnapshot;
export const delta = (options: Parameters<typeof wireDelta>[0] = {}): JoinDelta => v.parse(JoinReply, wireDelta(options)) as JoinDelta;
export const stateUpdate = (options: RoomOptions = {}): RoomStateUpdated => v.parse(RoomStateUpdated, wireStateUpdate(options));
