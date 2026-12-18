import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { decodeWireValue } from "./wire-json.ts";
import type {
  ActiveRunProjection,
  DriverState,
  JoinReply,
  JoinSnapshot,
  PendingApprovalProjection,
  PlanItem,
  RoomStateUpdated,
  SequencedFrame,
  TurnRef,
  WorktreeClaimProjection,
  WorktreeDiffProjection,
} from "./wire-schemas.ts";
import { JoinReply as JoinReplySchema, RoomStateUpdated as RoomStateUpdatedSchema, SequencedFrame as SequencedFrameSchema, TokenDelta as TokenDeltaSchema, TurnEnded as TurnEndedSchema } from "./wire-schemas.ts";
import { WorkroomChannel, turnKey, type ChannelHost } from "./workroom-channel.ts";
import { createWorkroomView } from "./workroom-store.ts";

const WORKROOM = "0193ad10-0000-7000-8000-0000000000aa";
const HUMAN_A = "0193ad10-0000-7000-8000-0000000000a1";
const HUMAN_B = "0193ad10-0000-7000-8000-0000000000b2";
const RUN_WRITER = "0193ad12-0000-7000-8000-0000000000a1";
const RUN_READONLY = "0193ad12-0000-7000-8000-0000000000b2";
const INSTANCE_ID = "0193ad13-0000-7000-8000-0000000000f1";
const WORKTREE_ID = "0193ad13-0000-7000-8000-0000000000f2";
const TURN_A: TurnRef = { run_id: RUN_WRITER, turn_id: "turn-a" };
const TURN_B: TurnRef = { run_id: RUN_READONLY, turn_id: "turn-b" };
const TURN_X: TurnRef = { run_id: RUN_READONLY, turn_id: "turn-absent" };
const TOTAL_EVENTS = 24;
const FINAL_A = 18;
const FINAL_B = 24;
const REDACT_A = 21;
const REDACT_B = 22;
const INITIAL_DRIVER: DriverState = { driver_user_id: HUMAN_A, driver_revision: 1, execution_mode: "interactive", mode_generation: 1 };
const CLAIM: WorktreeClaimProjection = {
  instance_id: INSTANCE_ID,
  worktree_id: WORKTREE_ID,
  owner_run_id: RUN_WRITER,
  active_switch_id: null,
  fenced_until_stop_of_run_id: null,
  lock_version: 1,
};
const VARIABLE_SEQS = [3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 20, 23] as const;

const eid = (seq: number): string => `0193ad11-0000-7000-8000-${String(seq).padStart(12, "0")}`;
const approvalId = (seq: number): string => `0193ad14-0000-7000-8000-${String(seq).padStart(12, "0")}`;
const occurredAt = (seq: number): string => `2026-12-10T10:00:${String(seq).padStart(2, "0")}Z`;
const hexHead = (tag: number): string => "abcdef0123456789"[tag % 16]?.repeat(40) ?? "a".repeat(40);

interface ServerState {
  readonly seq: number;
  readonly stateVersion: number;
  readonly redactionVersion: number;
  readonly driver: DriverState;
  readonly plan: readonly PlanItem[];
  readonly pendingApprovals: readonly PendingApprovalProjection[];
  readonly activeTurns: readonly TurnRef[];
  readonly finalizedTurns: readonly TurnRef[];
  readonly redactedTargets: ReadonlySet<number>;
}

interface Scenario {
  readonly seed: number;
  readonly pattern: readonly number[];
  readonly ops: readonly Op[];
}

type Op =
  | { readonly t: "frames"; readonly seqs: readonly number[] }
  | { readonly t: "state"; readonly at: number }
  | { readonly t: "delta"; readonly turn: number; readonly chunk: number; readonly nonce: number }
  | { readonly t: "ended"; readonly turn: number }
  | { readonly t: "undecodable" }
  | { readonly t: "failSnapshotPull" }
  | { readonly t: "reconnect"; readonly advance: number }
  | { readonly t: "redactReceipt" };

const rawDriver = (driver: DriverState) => ({
  user_id: driver.driver_user_id,
  revision: driver.driver_revision,
  execution_mode: driver.execution_mode,
  mode_generation: driver.mode_generation,
});

const planItem = (key: string, state: PlanItem["state"], ordinal: number): PlanItem => ({
  item_key: key,
  title: `Plan ${key}`,
  state,
  ordinal,
});

function makeRawEvents(seed: number, pattern: readonly number[]): Record<number, Record<string, unknown>> {
  const token = seed.toString(36);
  const events: Record<number, Record<string, unknown>> = {};
  const base = (seq: number) => ({
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: eid(seq),
    occurred_at: occurredAt(seq),
  });
  const message = (seq: number, body: string, agent?: { run?: string; turn?: string }) =>
    agent === undefined
      ? { ...base(seq), kind: "message", author_kind: "user", author_user_id: seq % 2 === 0 ? HUMAN_A : HUMAN_B, payload: { body } }
      : {
          ...base(seq),
          kind: "message",
          author_kind: "agent",
          author_agent_profile: "codex",
          ...(agent.run === undefined ? {} : { source_run_id: agent.run }),
          ...(agent.turn === undefined ? {} : { source_turn_id: agent.turn }),
          payload: { body },
        };
  events[1] = message(1, "base message");
  events[2] = message(2, `SECRET-S2-${token}`, {});
  for (let index = 0; index < VARIABLE_SEQS.length; index += 1) {
    const seq = VARIABLE_SEQS[index] ?? 3;
    const kind = pattern[index] ?? 0;
    if (kind === 0) events[seq] = message(seq, `SECRET-S${String(seq)}-${token}`, {});
    else if (kind === 1) events[seq] = message(seq, `progress ${String(seq)}`, {});
    else if (kind === 2) {
      const states: readonly PlanItem["state"][] = ["pending", "in_progress", "done", "blocked"];
      events[seq] = {
        ...base(seq),
        kind: "plan_updated",
        author_kind: "agent",
        author_agent_profile: "codex",
        payload: {
          items: [planItem("k1", states[seq % states.length] ?? "pending", 0), planItem("k2", "pending", 1)],
          updated_item_key: "k1",
          state: states[seq % states.length] ?? "pending",
        },
      };
    } else if (kind === 3) {
      events[seq] = {
        ...base(seq),
        kind: "approval_state",
        author_kind: "system",
        payload: {
          approval_request_id: approvalId(seq),
          status: "pending",
          run_id: RUN_WRITER,
          turn_id: TURN_A.turn_id,
          tool_name: "bash",
          command: `run ${String(seq)}`,
        },
      };
    } else {
      const modes: readonly DriverState["execution_mode"][] = ["interactive", "gdd", "trigger"];
      events[seq] = {
        ...base(seq),
        kind: "driver_changed",
        author_kind: "system",
        payload: {
          previous_driver_user_id: null,
          driver_user_id: seq % 2 === 0 ? HUMAN_B : HUMAN_A,
          driver_revision: seq,
          mode_generation: 1 + (seq % 3),
          execution_mode: modes[seq % 3] ?? "interactive",
          reason: "takeover",
        },
      };
    }
  }
  events[FINAL_A] = message(FINAL_A, "A complete", { run: RUN_WRITER, turn: TURN_A.turn_id });
  events[19] = message(19, `SECRET-S19-${token}`, {});
  events[REDACT_A] = {
    ...base(REDACT_A),
    kind: "redaction_applied",
    author_kind: "system",
    payload: { target_event_id: eid(2), target_seq: 2, redaction_version: 1 },
  };
  events[REDACT_B] = {
    ...base(REDACT_B),
    kind: "redaction_applied",
    author_kind: "system",
    payload: { target_event_id: eid(19), target_seq: 19, redaction_version: 2 },
  };
  events[FINAL_B] = message(FINAL_B, "B complete", { run: RUN_READONLY, turn: TURN_B.turn_id });
  return events;
}

function buildStates(rawEvents: Record<number, Record<string, unknown>>): ServerState[] {
  const states: ServerState[] = [];
  let redactedTargets: ReadonlySet<number> = new Set();
  let driver: DriverState = INITIAL_DRIVER;
  let plan: readonly PlanItem[] = [];
  let pending: readonly PendingApprovalProjection[] = [];
  let active: readonly TurnRef[] = [TURN_A, TURN_B];
  let finalized: readonly TurnRef[] = [];
  let redactionVersion = 0;
  states.push({ seq: 0, stateVersion: 1, redactionVersion: 0, driver, plan, pendingApprovals: pending, activeTurns: active, finalizedTurns: finalized, redactedTargets });
  for (let seq = 1; seq <= TOTAL_EVENTS; seq += 1) {
    const event = rawEvents[seq];
    if (event === undefined) throw new Error(`missing event ${String(seq)}`);
    if (seq === FINAL_A) {
      active = active.filter((turn) => turn.turn_id !== TURN_A.turn_id);
      finalized = finalized.concat(TURN_A);
    }
    if (seq === FINAL_B) {
      active = active.filter((turn) => turn.turn_id !== TURN_B.turn_id);
      finalized = finalized.concat(TURN_B);
    }
    const kind = event["kind"];
    if (kind === "plan_updated") {
      const payload = event["payload"] as { items: PlanItem[] };
      plan = payload.items.map((item) => item);
    } else if (kind === "approval_state" && seq !== REDACT_A && seq !== REDACT_B) {
      const payload = event["payload"] as {
        approval_request_id: string;
        status: "pending";
        run_id: string;
        turn_id: string;
        tool_name?: string;
        command?: string;
      };
      pending = pending.concat({
          approval_id: payload.approval_request_id,
          run_id: payload.run_id,
          turn_id: payload.turn_id,
          status: "pending",
          payload: {
            ...(payload.tool_name === undefined ? {} : { tool_name: payload.tool_name }),
            ...(payload.command === undefined ? {} : { command: payload.command }),
          },
          requested_at: occurredAt(seq),
        });
    } else if (kind === "driver_changed") {
      const payload = event["payload"] as {
        driver_user_id: string;
        driver_revision: number;
        mode_generation: number;
        execution_mode: DriverState["execution_mode"];
      };
      driver = {
        driver_user_id: payload.driver_user_id,
        driver_revision: payload.driver_revision,
        execution_mode: payload.execution_mode,
        mode_generation: payload.mode_generation,
      };
    } else if (kind === "redaction_applied") {
      const payload = event["payload"] as { target_seq: number; redaction_version: number };
      redactionVersion = payload.redaction_version;
      const next = new Set(redactedTargets);
      next.add(payload.target_seq);
      redactedTargets = next;
    }
    states.push({ seq, stateVersion: 1 + seq, redactionVersion, driver, plan, pendingApprovals: pending, activeTurns: active, finalizedTurns: finalized, redactedTargets });
  }
  return states;
}

const rawTombstone = (seq: number): Record<string, unknown> => ({
  seq,
  id: eid(seq),
  kind: "quarantined_tombstone",
  redacted_event_id: eid(seq),
  occurred_at: occurredAt(seq),
});

function stateAt(states: readonly ServerState[], seq: number): ServerState {
  const state = states[seq];
  if (state === undefined) throw new Error(`missing server state ${String(seq)}`);
  return state;
}

function rawFrameAt(seq: number, state: ServerState, rawEvents: Record<number, Record<string, unknown>>): Record<string, unknown> {
  if (state.redactedTargets.has(seq)) return rawTombstone(seq);
  const event = rawEvents[seq];
  if (event === undefined) throw new Error(`missing frame ${String(seq)}`);
  return event;
}

function diffAt(seq: number, seed: number): WorktreeDiffProjection | null {
  if (seq < 4) return null;
  return { branch: "main", head: hexHead(seed), dirty: seq % 2 === 0, changed_paths: (seq % 4) + 1, patch_preview: `+line-${String(seq)}` };
}

function activeRuns(state: ServerState): ActiveRunProjection[] {
  return state.activeTurns.map((turn) => ({
    run_id: turn.run_id,
    access_mode: turn.run_id === RUN_WRITER ? "writer" : "readonly",
    agent_profile: turn.run_id === RUN_WRITER ? "codex" : "omp",
    active_turn_id: turn.turn_id,
    state: "running",
  }));
}

function rawProjection(state: ServerState, seed: number): Record<string, unknown> {
  return {
    state_version: state.stateVersion,
    driver: rawDriver(state.driver),
    worktree_claim: CLAIM,
    active_runs: activeRuns(state),
    gdd_stage: null,
    plan: [...state.plan],
    diff: diffAt(state.seq, seed),
    pending_approvals: [...state.pendingApprovals],
    latest_switch: null,
  };
}

function rawJoinSnapshot(state: ServerState, seed: number, rawEvents: Record<number, Record<string, unknown>>): Record<string, unknown> {
  const recent: Record<string, unknown>[] = [];
  for (let seq = Math.max(1, state.seq - 99); seq <= state.seq; seq += 1) recent.push(rawFrameAt(seq, state, rawEvents));
  return {
    schema_version: "symmetry.v2.workroom_join",
    mode: "snapshot",
    workroom_id: WORKROOM,
    room_seq: state.seq,
    state_version: state.stateVersion,
    redaction_version: state.redactionVersion,
    active_turns: [...state.activeTurns],
    snapshot: {
      driver: rawDriver(state.driver),
      worktree_claim: CLAIM,
      contract_revision: { revision: 1, body: "contract" },
      plan: [...state.plan],
      gdd_stage: null,
      active_runs: activeRuns(state),
      pending_approvals: [...state.pendingApprovals],
      diff: diffAt(state.seq, seed),
      artifacts: [],
      recent_events: recent,
      finalized_turns: [...state.finalizedTurns],
      latest_switch: null,
    },
  };
}

function rawJoinDelta(
  state: ServerState,
  afterSeq: number,
  seed: number,
  rawEvents: Record<number, Record<string, unknown>>,
): Record<string, unknown> {
  const events: Record<string, unknown>[] = [];
  for (let seq = afterSeq + 1; seq <= state.seq; seq += 1) events.push(rawFrameAt(seq, state, rawEvents));
  return {
    schema_version: "symmetry.v2.workroom_join",
    mode: "delta",
    workroom_id: WORKROOM,
    room_seq: state.seq,
    state_version: state.stateVersion,
    redaction_version: state.redactionVersion,
    active_turns: [...state.activeTurns],
    events,
    projection: rawProjection(state, seed),
  };
}

function rawStateUpdate(state: ServerState, seed: number): Record<string, unknown> {
  return {
    workroom_id: WORKROOM,
    room_seq: state.seq,
    state_version: state.stateVersion,
    redaction_version: state.redactionVersion,
    driver: rawDriver(state.driver),
    worktree_claim: CLAIM,
    active_runs: activeRuns(state),
    active_turns: [...state.activeTurns],
    gdd_stage: null,
    plan: [...state.plan],
    diff: diffAt(state.seq, seed),
    pending_approvals: [...state.pendingApprovals],
    latest_switch: null,
  };
}

function decodeJoin(raw: unknown): JoinSnapshot {
  const decoded = decodeWireValue(JoinReplySchema, raw);
  if (!decoded.ok) throw new Error(`join decode failed: ${decoded.error.path} ${decoded.error.message}`);
  if (decoded.data.mode === "snapshot") return decoded.data;
  throw new Error("expected snapshot");
}

function decodeJoinAny(raw: unknown): JoinReply {
  const decoded = decodeWireValue(JoinReplySchema, raw);
  if (!decoded.ok) throw new Error(`join decode failed: ${decoded.error.path} ${decoded.error.message}`);
  return decoded.data;
}

function decodeFrame(raw: unknown): SequencedFrame {
  const decoded = decodeWireValue(SequencedFrameSchema, raw);
  if (!decoded.ok) throw new Error(`frame decode failed: ${decoded.error.path} ${decoded.error.message}`);
  return decoded.data;
}

function decodeState(raw: unknown): RoomStateUpdated {
  const decoded = decodeWireValue(RoomStateUpdatedSchema, raw);
  if (!decoded.ok) throw new Error(`state decode failed: ${decoded.error.path} ${decoded.error.message}`);
  return decoded.data;
}

class PropertyHost implements ChannelHost {
  readonly joinRequests: { afterSeq: number; redactionVersion: number }[] = [];
  pulls = 0;
  pendingSnapshot = false;
  join(afterSeq: number, redactionVersion: number): void {
    this.joinRequests.push({ afterSeq, redactionVersion });
  }
  pullSnapshot(): void {
    this.pulls += 1;
    this.pendingSnapshot = true;
  }
}

const seqsOf = (channel: WorkroomChannel): number[] => channel.entries.map((entry) => entry.seq);

const framesOpArb = fc.array(fc.integer({ min: 1, max: TOTAL_EVENTS }), { minLength: 1, maxLength: 4 }).map((seqs): Op => ({ t: "frames", seqs }));
const stateOpArb = fc.integer({ min: 0, max: TOTAL_EVENTS }).map((at): Op => ({ t: "state", at }));
const deltaOpArb = fc
  .record({
    turn: fc.integer({ min: 0, max: 2 }),
    chunk: fc.integer({ min: 1, max: 5 }),
    nonce: fc.integer({ min: 0, max: 9999 }),
  })
  .map(({ turn, chunk, nonce }): Op => ({ t: "delta", turn, chunk, nonce }));
const endedOpArb = fc.integer({ min: 0, max: 1 }).map((turn): Op => ({ t: "ended", turn }));
const undecodableOpArb = fc.constant<Op>({ t: "undecodable" });
const failSnapshotPullOpArb = fc.constant<Op>({ t: "failSnapshotPull" });
const reconnectOpArb = fc.integer({ min: 0, max: 4 }).map((advance): Op => ({ t: "reconnect", advance }));
const redactReceiptOpArb = fc.constant<Op>({ t: "redactReceipt" });
const opArb = fc.oneof(
  framesOpArb,
  framesOpArb,
  framesOpArb,
  stateOpArb,
  stateOpArb,
  deltaOpArb,
  deltaOpArb,
  deltaOpArb,
  endedOpArb,
  undecodableOpArb,
  failSnapshotPullOpArb,
  failSnapshotPullOpArb,
  reconnectOpArb,
  reconnectOpArb,
  redactReceiptOpArb,
);
const scenarioArb: fc.Arbitrary<Scenario> = fc.record({
  seed: fc.integer({ min: 0, max: 1_000_000 }),
  pattern: fc.array(fc.integer({ min: 0, max: 4 }), { minLength: VARIABLE_SEQS.length, maxLength: VARIABLE_SEQS.length }),
  ops: fc.array(opArb, { minLength: 5, maxLength: 24 }),
});

describe("Goal 0032 Workroom thin projection properties", () => {
  it("converges to the authoritative snapshot after reordering, duplicates, gaps, previews, reconnects, and redactions", () => {
    fc.assert(
      fc.property(scenarioArb, (scenario) => {
        const rawEvents = makeRawEvents(scenario.seed, scenario.pattern);
        const states = buildStates(rawEvents);
        const targetVersionBySeq = new Map<number, number>();
        for (const event of Object.values(rawEvents)) {
          if (event["kind"] !== "redaction_applied") continue;
          const payload = event["payload"] as { target_seq: number; redaction_version: number };
          targetVersionBySeq.set(payload.target_seq, payload.redaction_version);
        }
        const secretTwo = `SECRET-S2-${scenario.seed.toString(36)}`;
        const secretNineteen = `SECRET-S19-${scenario.seed.toString(36)}`;
        const redactedSecrets = [
          { version: 1, body: secretTwo },
          { version: 2, body: secretNineteen },
        ] as const;

        let committed = 0;
        const host = new PropertyHost();
        const channel = new WorkroomChannel(host);
        const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
        channel.connect();
        channel.applyJoinReply(decodeJoin(rawJoinSnapshot(stateAt(states, 0), scenario.seed, rawEvents)));
        view.sync();

        const drainSnapshot = (): void => {
          if (!host.pendingSnapshot) return;
          host.pendingSnapshot = false;
          channel.applyJoinReply(decodeJoin(rawJoinSnapshot(stateAt(states, committed), scenario.seed, rawEvents)));
          view.sync();
          expect(channel.phase).toBe("live");
          expect(channel.roomSeq).toBe(committed);
        };

        const assertInvariants = (): void => {
          view.sync();
          view.flushStreams();
          expect(channel.phase).toBe("live");
          expect(channel.needsSnapshot).toBe(false);
          expect(channel.roomSeq).toBe(committed);
          expect(seqsOf(channel)).toEqual(Array.from({ length: committed }, (_, index) => index + 1));
          const projectionState = stateAt(states, channel.stateVersion - 1);
          expect(channel.plan).toEqual(projectionState.plan);
          expect(channel.pendingApprovals).toEqual(projectionState.pendingApprovals);
          expect(channel.driver).toEqual(projectionState.driver);
          expect(channel.diff).toEqual(diffAt(projectionState.seq, scenario.seed));
          expect(channel.latestSwitch).toBeNull();
          const serverState = stateAt(states, committed);
          const serverActive = new Set(serverState.activeTurns.map((turn) => turnKey(turn.run_id, turn.turn_id)));
          for (const key of channel.streamingBuffers.keys()) {
            expect(serverActive.has(key)).toBe(true);
            expect(channel.activeTurns.has(key)).toBe(true);
            expect(channel.finalizedTurns.has(key)).toBe(false);
          }
          for (const key of channel.activeTurns) {
            expect(serverActive.has(key)).toBe(true);
            expect(channel.finalizedTurns.has(key)).toBe(false);
          }
          for (const key of view.keys()) {
            if (!key.startsWith("stream:")) continue;
            const turn = key.slice("stream:".length);
            expect(serverActive.has(turn)).toBe(true);
            expect(channel.activeTurns.has(turn)).toBe(true);
          }
          for (const key of Object.keys(view.streamText)) {
            expect(serverActive.has(key)).toBe(true);
            expect(channel.activeTurns.has(key)).toBe(true);
          }
          for (const { version, body } of redactedSecrets) {
            if (channel.redactionVersion < version) continue;
            expect(JSON.stringify(channel.entries)).not.toContain(body);
            expect(JSON.stringify(view.entries())).not.toContain(body);
            const renderedRows = view.keys().map((key) => view.row(key));
            expect(JSON.stringify(renderedRows)).not.toContain(body);
            expect(JSON.stringify({ ...view.streamText })).not.toContain(body);
            expect(JSON.stringify([...channel.streamingBuffers.values()].map((buffer) => buffer.text))).not.toContain(body);
          }
        };

        assertInvariants();

        for (const op of scenario.ops) {
          if (op.t === "frames") {
            const maxSeq = Math.max(...op.seqs);
            committed = Math.max(committed, maxSeq);
            const stateBefore = stateAt(states, committed);
            let expected = channel.roomSeq;
            let sawGap = false;
            for (const seq of op.seqs) {
              if (seq <= expected) continue;
              if (seq === expected + 1) expected = seq;
              else {
                sawGap = true;
                break;
              }
            }
            const pullsBefore = host.pulls;
            for (const seq of op.seqs) {
              channel.receiveFrame(decodeFrame(rawFrameAt(seq, stateBefore, rawEvents)));
            }
            const pullsDelta = host.pulls - pullsBefore;
            if (sawGap) {
              expect(pullsDelta).toBe(1);
              expect(channel.phase).toBe("joining");
              expect(channel.roomSeq).toBe(expected);
              expect(channel.entries).toEqual([]);
              drainSnapshot();
            } else {
              expect(pullsDelta).toBe(0);
              expect(channel.phase).toBe("live");
              expect(channel.roomSeq).toBe(committed);
            }
          } else if (op.t === "state") {
            const at = Math.min(committed, op.at);
            const rawUpdate = rawStateUpdate(stateAt(states, at), scenario.seed);
            const update = decodeState(rawUpdate);
            const pullsBefore = host.pulls;
            const redactionBefore = channel.redactionVersion;
            channel.receiveRoomStateUpdated(update);
            const expectsPull = update.redaction_version > redactionBefore;
            if (expectsPull) {
              expect(host.pulls - pullsBefore).toBe(1);
              expect(channel.phase).toBe("joining");
              expect(channel.entries).toEqual([]);
              drainSnapshot();
            } else {
              expect(host.pulls - pullsBefore).toBe(0);
            }
          } else if (op.t === "delta") {
            const turn = op.turn === 0 ? TURN_A : op.turn === 1 ? TURN_B : TURN_X;
            const raw = { ...turn, chunk_seq: op.chunk, text: `PREVIEW-${String(op.turn)}-${String(op.chunk)}-${String(op.nonce)}` };
            const decoded = decodeWireValue(TokenDeltaSchema, raw);
            if (!decoded.ok) throw new Error(`token decode failed: ${decoded.error.message}`);
            channel.receiveTokenDelta(decoded.data);
          } else if (op.t === "ended") {
            const turn = op.turn === 0 ? TURN_A : TURN_B;
            const raw = { ...turn, outcome: "completed" };
            const decoded = decodeWireValue(TurnEndedSchema, raw);
            if (!decoded.ok) throw new Error(`turn end decode failed: ${decoded.error.message}`);
            channel.receiveTurnEnded(decoded.data);
          } else if (op.t === "undecodable") {
            const pullsBefore = host.pulls;
            channel.receiveUndecodableFrame();
            expect(host.pulls - pullsBefore).toBe(1);
            expect(channel.phase).toBe("joining");
            expect(channel.entries).toEqual([]);
            drainSnapshot();
          } else if (op.t === "failSnapshotPull") {
            const pullsBefore = host.pulls;
            channel.receiveUndecodableFrame();
            expect(host.pulls - pullsBefore).toBe(1);
            expect(channel.phase).toBe("joining");
            expect(channel.entries).toEqual([]);
            expect(channel.needsSnapshot).toBe(true);
            host.pendingSnapshot = false;
            channel.connectionLost();
            expect(channel.phase).toBe("idle");
            channel.connect();
            const request = host.joinRequests.at(-1);
            if (request === undefined) throw new Error("join request missing");
            expect(request.afterSeq).toBe(0);
            const serverState = stateAt(states, committed);
            channel.applyJoinReply(decodeJoin(rawJoinSnapshot(serverState, scenario.seed, rawEvents)));
            drainSnapshot();
            expect(host.pulls - pullsBefore).toBe(1);
            expect(channel.phase).toBe("live");
            expect(channel.needsSnapshot).toBe(false);
            expect(channel.roomSeq).toBe(committed);
          } else if (op.t === "reconnect") {
            committed = Math.min(TOTAL_EVENTS, committed + op.advance);
            channel.connectionLost();
            expect(channel.phase).toBe("idle");
            channel.connect();
            const request = host.joinRequests.at(-1);
            if (request === undefined) throw new Error("join request missing");
            if (channel.needsSnapshot) expect(request.afterSeq).toBe(0);
            const serverState = stateAt(states, committed);
            const snapshotNeeded =
              request.afterSeq === 0 ||
              request.redactionVersion !== serverState.redactionVersion ||
              committed < request.afterSeq ||
              committed - request.afterSeq > 25;
            const reply = snapshotNeeded
              ? rawJoinSnapshot(serverState, scenario.seed, rawEvents)
              : rawJoinDelta(serverState, request.afterSeq, scenario.seed, rawEvents);
            const pullsBefore = host.pulls;
            channel.applyJoinReply(decodeJoinAny(reply));
            drainSnapshot();
            expect(host.pulls - pullsBefore).toBe(0);
            expect(channel.roomSeq).toBe(committed);
          } else {
            const nextVersion = stateAt(states, committed).redactionVersion;
            const redactionBefore = channel.redactionVersion;
            const pullsBefore = host.pulls;
            channel.noteRedactionVersion(nextVersion);
            if (nextVersion > redactionBefore) {
              expect(host.pulls - pullsBefore).toBe(1);
              expect(channel.phase).toBe("joining");
              expect(channel.entries).toEqual([]);
              drainSnapshot();
            } else {
              expect(host.pulls - pullsBefore).toBe(0);
            }
          }
          assertInvariants();
        }

        if (host.pendingSnapshot) drainSnapshot();
        expect(channel.phase).toBe("live");
        expect(channel.roomSeq).toBe(committed);
        expect(channel.needsSnapshot).toBe(false);
        view.sync();
        view.flushStreams();

        // Without forcing another snapshot, the drained channel matches the authoritative
        // server snapshot at its final watermark triple.
        const finalProjectionState = stateAt(states, channel.stateVersion - 1);
        const finalDiff = diffAt(finalProjectionState.seq, scenario.seed);
        expect(channel.plan).toEqual(finalProjectionState.plan);
        expect(channel.pendingApprovals).toEqual(finalProjectionState.pendingApprovals);
        expect(channel.driver).toEqual(finalProjectionState.driver);
        expect(channel.diff).toEqual(finalDiff);
        expect(channel.latestSwitch).toBeNull();
        expect(view.plan()).toEqual(finalProjectionState.plan);
        expect(view.pendingApprovals()).toEqual(finalProjectionState.pendingApprovals);
        expect(view.driver()).toEqual(finalProjectionState.driver);
        expect(view.diff()).toEqual(finalDiff);
        expect(view.latestSwitch()).toBeNull();
        expect(seqsOf(channel)).toEqual(Array.from({ length: committed }, (_, index) => index + 1));
        for (let seq = 1; seq <= committed; seq += 1) {
          const targetVersion = targetVersionBySeq.get(seq);
          const raw = rawEvents[seq];
          if (raw === undefined) throw new Error(`missing raw event ${String(seq)}`);
          const frame = decodeFrame(
            targetVersion !== undefined && targetVersion <= channel.redactionVersion ? rawTombstone(seq) : raw,
          );
          const entry = channel.entries[seq - 1];
          if (entry === undefined) throw new Error(`missing timeline entry ${String(seq)}`);
          expect(entry.seq).toBe(seq);
          if (frame.kind === "quarantined_tombstone") expect(entry.type).toBe("tombstone");
          else expect(entry.type === "event" ? entry.event.kind : null).toBe(frame.kind);
        }
        expect(view.entries()).toEqual(channel.entries);
      }),
      { numRuns: 1000 },
    );
  });
});
