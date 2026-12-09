import fc from "fast-check";
import { describe, expect, it } from "vitest";
import {
  HIDDEN_BUFFER_CAP_BYTES,
  OUT_OF_ORDER_CAP,
  WINDOW_MAX_EVENTS,
  WorkroomChannel,
  turnKey,
  type ChannelHost,
} from "./workroom-channel.ts";
import type { DriverState, JoinDelta, JoinSnapshot, RoomEvent, SequencedFrame, TurnRef } from "./wire-schemas.ts";

const RUNS = { numRuns: 1000 };

class FakeHost implements ChannelHost {
  joins: Array<{ afterSeq: number; redactionVersion: number }> = [];
  gapTimerArmed = false;
  fetches: Array<{ afterSeq: number; toSeq: number }> = [];
  join(afterSeq: number, redactionVersion: number): void {
    this.joins.push({ afterSeq, redactionVersion });
  }
  armGapTimer(): void {
    this.gapTimerArmed = true;
  }
  cancelGapTimer(): void {
    this.gapTimerArmed = false;
  }
  fetchGap(afterSeq: number, toSeq: number): void {
    this.fetches.push({ afterSeq, toSeq });
  }
}

const DRIVER: DriverState = { driver_user_id: "alice", driver_revision: 1, execution_mode: "gdd_auto", mode_generation: 1 };

function event(seq: number, extra: Partial<RoomEvent> = {}): RoomEvent {
  return {
    workroom_id: "w1",
    seq,
    id: `e${String(seq)}`,
    kind: "message",
    author_kind: "human",
    payload: { body: `body ${String(seq)}` },
    occurred_at: "2026-12-09T10:00:00Z",
    ...extra,
  };
}

function snapshot(cut: number, extra: Partial<JoinSnapshot> = {}): JoinSnapshot {
  return {
    mode: "snapshot",
    cut_seq: cut,
    redaction_version: 0,
    recent_events: Array.from({ length: cut }, (_, i) => event(i + 1)),
    finalized_turns: [],
    active_turns: [],
    driver: DRIVER,
    plan: null,
    contract_rev: 1,
    worktree_claim: null,
    gdd_stage: null,
    ...extra,
  };
}

function live(cut = 0, extra: Partial<JoinSnapshot> = {}): { channel: WorkroomChannel; host: FakeHost } {
  const host = new FakeHost();
  const channel = new WorkroomChannel(host);
  channel.connect();
  channel.applyJoinReply(snapshot(cut, extra));
  return { channel, host };
}

function expectContiguousWindow(channel: WorkroomChannel): void {
  channel.entries.forEach((entry, index) => {
    const previous = channel.entries[index - 1];
    if (previous !== undefined) expect(entry.seq).toBe(previous.seq + 1);
  });
  const tail = channel.entries.at(-1);
  if (tail !== undefined && !channel.hasNewer) expect(tail.seq).toBe(channel.contiguousSeq);
}

/** Delivers `order` (indexes into `truth`), firing the gap timer at chosen steps and serving catch-up from truth. */
function deliver(channel: WorkroomChannel, host: FakeHost, truth: SequencedFrame[], order: number[], fireAt: Set<number>): void {
  let contiguous = channel.contiguousSeq;
  order.forEach((index, step) => {
    const frame = truth[index];
    if (frame !== undefined) channel.receiveFrame(frame);
    expect(channel.contiguousSeq).toBeGreaterThanOrEqual(contiguous);
    contiguous = channel.contiguousSeq;
    expect(channel.pendingOutOfOrder.size).toBeLessThanOrEqual(OUT_OF_ORDER_CAP);
    for (const seq of channel.pendingOutOfOrder.keys()) expect(seq).toBeGreaterThan(channel.contiguousSeq + 1);
    if (fireAt.has(step) && host.gapTimerArmed) serveGap(channel, host, truth);
  });
  while (channel.pendingOutOfOrder.size > 0) serveGap(channel, host, truth);
}

function serveGap(channel: WorkroomChannel, host: FakeHost, truth: SequencedFrame[]): void {
  channel.gapTimerFired();
  const request = host.fetches.at(-1);
  if (request === undefined) return;
  host.fetches = [];
  channel.applyCatchUp(truth.filter((frame) => frame.seq > request.afterSeq && frame.seq <= request.toSeq));
}

describe("WorkroomChannel contiguous room_seq", () => {
  it("buffers 12 before 11, never advances past the gap, then drains in order", () => {
    const { channel, host } = live(10);
    channel.receiveFrame(event(12));
    expect(channel.contiguousSeq).toBe(10);
    expect(channel.pendingOutOfOrder.has(12)).toBe(true);
    expect(host.gapTimerArmed).toBe(true);
    channel.receiveFrame(event(11));
    expect(channel.contiguousSeq).toBe(12);
    expect(channel.pendingOutOfOrder.size).toBe(0);
    expect(host.gapTimerArmed).toBe(false);
    expect(channel.entries.map((entry) => entry.seq).slice(-3)).toEqual([10, 11, 12]);
  });

  it("converges on any delivery order with duplicates, drops and 250 ms gap catch-up", () => {
    fc.assert(
      fc.property(
        fc.integer({ min: 1, max: 60 }).chain((n) =>
          fc.tuple(
            fc.constant(n),
            fc.array(fc.integer({ min: 0, max: n - 1 }), { maxLength: n * 2 }),
            fc.uniqueArray(fc.nat(n * 2), { maxLength: 8 }),
          ),
        ),
        ([n, order, fireSteps]) => {
          const { channel, host } = live(0);
          const truth = Array.from({ length: n }, (_, i) => event(i + 1));
          deliver(channel, host, truth, order, new Set(fireSteps));
          // Frames never delivered live arrive through catch-up or a snapshot reset.
          if (channel.contiguousSeq < n && channel.phase === "live") {
            channel.receiveFrame(event(n));
            while (channel.pendingOutOfOrder.size > 0) serveGap(channel, host, truth);
          }
          if (channel.phase === "joining") channel.applyJoinReply(snapshot(n));
          expect(channel.contiguousSeq).toBe(n);
          expect(channel.entries.map((entry) => entry.seq)).toEqual(truth.map((frame) => frame.seq));
          expectContiguousWindow(channel);
        },
      ),
      RUNS,
    );
  });

  it("falls back to a cut_seq snapshot when more than 64 frames wait out of order", () => {
    const { channel, host } = live(1);
    for (let seq = 3; seq <= 3 + OUT_OF_ORDER_CAP; seq += 1) channel.receiveFrame(event(seq));
    expect(channel.phase).toBe("joining");
    expect(host.joins.at(-1)).toEqual({ afterSeq: 0, redactionVersion: 0 });
    expect(channel.pendingOutOfOrder.size).toBe(0);
  });
});

describe("WorkroomChannel history paging", () => {
  it("pages a 2,000-event room in both directions within the window bounds, publishing every change", () => {
    const ROOM = 2000;
    const history = (from: number, to: number): RoomEvent[] =>
      Array.from({ length: Math.max(0, Math.min(to, ROOM) - Math.max(1, from) + 1) }, (_, i) => event(Math.max(1, from) + i));
    fc.assert(
      fc.property(fc.array(fc.record({ older: fc.boolean(), size: fc.integer({ min: 1, max: 250 }) }), { maxLength: 40 }), (pages) => {
        const { channel } = live(0, { cut_seq: ROOM, recent_events: history(ROOM - WINDOW_MAX_EVENTS + 1, ROOM) });
        for (const page of pages) {
          const first = channel.entries[0]?.seq ?? 1;
          const last = channel.entries.at(-1)?.seq ?? ROOM;
          const before = { revision: channel.revision, first, last };
          if (page.older) channel.prependHistory(history(first - page.size, first - 1));
          else channel.appendHistory(history(last + 1, last + page.size));
          const changed = channel.entries[0]?.seq !== before.first || channel.entries.at(-1)?.seq !== before.last;
          // The view re-projects on revision changes only: a moved window must bump it.
          if (changed) expect(channel.revision).toBeGreaterThan(before.revision);
          expect(channel.entries.length).toBeLessThanOrEqual(WINDOW_MAX_EVENTS);
          expectContiguousWindow(channel);
          expect(channel.hasNewer).toBe((channel.entries.at(-1)?.seq ?? ROOM) < ROOM);
        }
      }),
      RUNS,
    );
  });
});

describe("WorkroomChannel redaction", () => {
  it("keeps tombstones contiguous and evicts redacted payloads live", () => {
    fc.assert(
      fc.property(
        fc.integer({ min: 2, max: 40 }).chain((n) =>
          fc.tuple(fc.constant(n), fc.uniqueArray(fc.integer({ min: 1, max: n }), { maxLength: n }), fc.boolean()),
        ),
        ([n, targets, liveRedaction]) => {
          const { channel } = live(0);
          const tombstoned = new Set(liveRedaction ? [] : targets.slice(0, 1));
          let seq = 0;
          for (let i = 1; i <= n; i += 1) {
            seq += 1;
            channel.receiveFrame(
              tombstoned.has(i) ? { seq, kind: "quarantined_tombstone", redacted_event_id: `e${String(seq)}` } : event(seq),
            );
          }
          let version = 0;
          const redacted = liveRedaction ? targets : [];
          for (const target of redacted) {
            seq += 1;
            version += 1;
            channel.receiveFrame(
              event(seq, {
                kind: "redaction_applied",
                payload: { target_event_id: `e${String(target)}`, target_seq: target, redaction_version: version },
              }),
            );
          }
          expect(channel.contiguousSeq).toBe(seq);
          expect(channel.redactionVersion).toBe(version);
          expectContiguousWindow(channel);
          for (const entry of channel.entries) {
            const seqTarget = entry.seq;
            const shouldBeTombstone = seqTarget <= n && (tombstoned.has(seqTarget) || redacted.includes(seqTarget));
            expect(entry.type === "tombstone").toBe(shouldBeTombstone);
          }
        },
      ),
      RUNS,
    );
  });

  it("resets to an authoritative snapshot on a redaction_version jump", () => {
    const { channel, host } = live(3);
    channel.receiveFrame(
      event(4, { kind: "redaction_applied", payload: { target_event_id: "e2", target_seq: 2, redaction_version: 3 } }),
    );
    expect(channel.phase).toBe("joining");
    expect(host.joins.at(-1)?.afterSeq).toBe(0);
  });
});

const turnRef = (i: number): TurnRef => ({ run_id: `run${String(i % 3)}`, turn_id: `t${String(i)}` });

describe("WorkroomChannel turns and warm replay", () => {
  it("reconciles streaming buffers to active_turns on every join reply, including events: []", () => {
    fc.assert(
      fc.property(
        fc.uniqueArray(fc.nat(12), { maxLength: 8 }),
        fc.uniqueArray(fc.nat(12), { maxLength: 8 }),
        fc.nat(5),
        (initiallyActive, stillActive, missed) => {
          const { channel, host } = live(5, { active_turns: initiallyActive.map(turnRef) });
          for (const i of initiallyActive) {
            const ref = turnRef(i);
            expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 0, text: "partial " })).toBe("applied");
          }
          channel.connect();
          expect(host.joins.at(-1)).toEqual({ afterSeq: 5, redactionVersion: 0 });
          const delta: JoinDelta = {
            mode: "delta",
            cut_seq: 5 + missed,
            redaction_version: 0,
            active_turns: stillActive.map(turnRef),
            events: Array.from({ length: missed }, (_, i) => event(6 + i)),
          };
          channel.applyJoinReply(delta);
          expect(channel.phase).toBe("live");
          expect(channel.contiguousSeq).toBe(5 + missed);
          const active = new Set(stillActive.map((i) => turnKey(turnRef(i).run_id, turnRef(i).turn_id)));
          for (const key of channel.streamingBuffers.keys()) expect(active.has(key)).toBe(true);
          for (const i of initiallyActive) {
            const ref = turnRef(i);
            const outcome = channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "x" });
            expect(outcome).toBe(stillActive.includes(i) ? "applied" : "inactive");
          }
        },
      ),
      RUNS,
    );
  });

  it("rejects late chunks after message / held_draft / switch_receipt finalization, across reconnects", () => {
    fc.assert(
      fc.property(fc.constantFrom("message", "held_draft", "switch_receipt" as const), fc.boolean(), (kind, reconnect) => {
        const ref = { run_id: "r1", turn_id: "t1" };
        const { channel } = live(1, { active_turns: [ref] });
        expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 0, text: "a" })).toBe("applied");
        channel.receiveFrame(event(2, { kind, author_kind: "agent", source_run_id: "r1", source_turn_id: "t1" }));
        expect(channel.streamingBuffers.size).toBe(0);
        if (reconnect) {
          channel.connect();
          // A stale server view still listing the turn cannot resurrect it.
          channel.applyJoinReply({ mode: "delta", cut_seq: 2, redaction_version: 0, active_turns: [ref], events: [] });
        }
        expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "late" })).toBe("finalized");
        channel.receiveTurnStarted(ref);
        expect(channel.activeTurns.size).toBe(0);
      }),
      RUNS,
    );
  });

  it("buffers live frames during a join and discards those at or below cut_seq", () => {
    const host = new FakeHost();
    const channel = new WorkroomChannel(host);
    channel.connect();
    channel.receiveFrame(event(3));
    channel.receiveFrame(event(5));
    channel.receiveFrame(event(6));
    channel.applyJoinReply(snapshot(5));
    expect(channel.contiguousSeq).toBe(6);
    expect(channel.entries.map((entry) => entry.seq)).toEqual([1, 2, 3, 4, 5, 6]);
  });
});

type Step =
  | { t: "begin"; id: number; kind: "take_driver" | "pause_takeover" }
  | { t: "accept"; id: number; outcome: "superseded" | "potentially_issued" | "already_issued" | "unknown_needs_readback" | null }
  | { t: "reject"; id: number; error: "driver_revision_mismatch" | "stale_generation" };

const stepArb: fc.Arbitrary<Step> = fc.oneof(
  fc.record({ t: fc.constant("begin" as const), id: fc.nat(4), kind: fc.constantFrom("take_driver" as const, "pause_takeover" as const) }),
  fc.record({
    t: fc.constant("accept" as const),
    id: fc.nat(4),
    outcome: fc.constantFrom("superseded" as const, "potentially_issued" as const, "already_issued" as const, "unknown_needs_readback" as const, null),
  }),
  fc.record({ t: fc.constant("reject" as const), id: fc.nat(4), error: fc.constantFrom("driver_revision_mismatch" as const, "stale_generation" as const) }),
);

describe("WorkroomChannel commands", () => {
  it("never grants authority from pending or rejected takeover commands and surfaces Mode 3 outcomes", () => {
    fc.assert(
      fc.property(fc.array(stepArb, { maxLength: 30 }), (steps) => {
        const { channel } = live(1);
        let revision = DRIVER.driver_revision;
        const accepted = new Set<string>();
        for (const step of steps) {
          const id = `c${String(step.id)}`;
          const before = channel.driver;
          const existing = channel.commands.get(id);
          if (step.t === "begin") {
            const entry = channel.beginCommand(step.kind, id);
            if (existing !== undefined) expect(entry).toBe(existing);
            expect(channel.driver).toBe(before);
          } else if (step.t === "reject") {
            channel.commandRejected({ client_msg_id: id, error: step.error });
            expect(channel.driver).toBe(before);
            if (existing?.status === "pending") expect(channel.commands.get(id)).toMatchObject({ status: "rejected", reason: step.error });
            else expect(channel.commands.get(id)).toBe(existing);
          } else {
            revision += 1;
            const driver: DriverState = { ...DRIVER, driver_user_id: "bob", driver_revision: revision, execution_mode: "co_working" };
            channel.commandAccepted({ client_msg_id: id, status: "accepted", driver, intent_outcome: step.outcome });
            if (existing === undefined || existing.status === "rejected") {
              expect(channel.driver).toBe(before);
              expect(channel.commands.get(id)).toBe(existing);
            } else {
              accepted.add(id);
              expect(channel.driver).toEqual(driver);
              expect(channel.commands.get(id)).toMatchObject({ status: "synced", outcome: step.outcome ?? existing.outcome });
            }
          }
        }
        if (accepted.size === 0) expect(channel.driver).toEqual(DRIVER);
      }),
      RUNS,
    );
  });

  it("reconciles a duplicated client_msg_id into one optimistic entry and one timeline row", () => {
    fc.assert(
      fc.property(fc.integer({ min: 1, max: 5 }), fc.integer({ min: 1, max: 4 }), (begins, echoes) => {
        const { channel } = live(1);
        const first = channel.beginCommand("post_message", "m1", "hello");
        for (let i = 1; i < begins; i += 1) expect(channel.beginCommand("post_message", "m1", "hello")).toBe(first);
        for (let i = 0; i < echoes; i += 1) channel.receiveFrame(event(2, { client_msg_id: "m1" }));
        channel.commandAccepted({ client_msg_id: "m1", status: "accepted", seq: 2 });
        expect(channel.commands.size).toBe(1);
        expect(channel.commands.get("m1")).toMatchObject({ status: "synced", seq: 2 });
        expect(channel.entries.filter((entry) => entry.seq === 2)).toHaveLength(1);
      }),
      RUNS,
    );
  });
});

describe("WorkroomChannel hidden tab", () => {
  it("coalesces hidden deltas under 256 KB and resnapshots on overflow or hidden gaps", () => {
    fc.assert(
      fc.property(
        fc.array(fc.integer({ min: 1, max: 96 * 1024 }), { minLength: 1, maxLength: 12 }),
        fc.boolean(),
        (sizes, gapWhileHidden) => {
          const ref = { run_id: "r", turn_id: "t" };
          const { channel, host } = live(3, { active_turns: [ref] });
          channel.receiveTokenDelta({ ...ref, chunk_seq: 0, text: "v" });
          channel.takeDirtyStreams();
          channel.setHidden(true);
          let total = 0;
          let expected = "v";
          sizes.forEach((size, i) => {
            const text = "x".repeat(size);
            channel.receiveTokenDelta({ ...ref, chunk_seq: i + 1, text });
            expect(channel.hiddenBufferedBytes()).toBeLessThanOrEqual(HIDDEN_BUFFER_CAP_BYTES);
            total += size;
            expected += text;
          });
          if (gapWhileHidden) channel.receiveFrame(event(5));
          expect(channel.streamingBuffers.get(turnKey("r", "t"))?.text).toBe("v");
          const joinsBefore = host.joins.length;
          channel.setHidden(false);
          if (total > HIDDEN_BUFFER_CAP_BYTES || gapWhileHidden) {
            expect(host.joins.length).toBe(joinsBefore + 1);
            expect(host.joins.at(-1)?.afterSeq).toBe(0);
          } else {
            expect(host.joins.length).toBe(joinsBefore);
            expect(channel.takeDirtyStreams()).toEqual([turnKey("r", "t")]);
            expect(channel.streamingBuffers.get(turnKey("r", "t"))?.text).toBe(expected);
          }
        },
      ),
      RUNS,
    );
  });
});

const fuzzRef = (turn: number): TurnRef => ({ run_id: "r", turn_id: `t${String(turn)}` });

describe("WorkroomChannel lifecycle fuzz", () => {
  type FuzzStep =
    | { t: "grow"; n: number }
    | { t: "deliver"; back: number }
    | { t: "connect" }
    | { t: "reply"; snapshot: boolean }
    | { t: "gap"; ok: boolean }
    | { t: "start" | "end"; turn: number }
    | { t: "delta"; turn: number; chunk: number; size: number }
    | { t: "hidden"; on: boolean }
    | { t: "page"; older: boolean }
    | { t: "flush" };
  const fuzzStep: fc.Arbitrary<FuzzStep> = fc.oneof(
    fc.record({ t: fc.constant("grow" as const), n: fc.integer({ min: 1, max: 30 }) }),
    fc.record({ t: fc.constant("deliver" as const), back: fc.nat(40) }),
    fc.constant({ t: "connect" as const }),
    fc.record({ t: fc.constant("reply" as const), snapshot: fc.boolean() }),
    fc.record({ t: fc.constant("gap" as const), ok: fc.boolean() }),
    fc.record({ t: fc.constantFrom("start" as const, "end" as const), turn: fc.nat(3) }),
    fc.record({ t: fc.constant("delta" as const), turn: fc.nat(3), chunk: fc.nat(30), size: fc.constantFrom(8, 4096, 70_000) }),
    fc.record({ t: fc.constant("hidden" as const), on: fc.boolean() }),
    fc.record({ t: fc.constant("page" as const), older: fc.boolean() }),
    fc.constant({ t: "flush" as const }),
  );

  it("keeps every invariant under arbitrary interleavings of all channel inputs", () => {
    fc.assert(
      fc.property(fc.array(fuzzStep, { minLength: 1, maxLength: 120 }), (steps) => {
        const server: RoomEvent[] = [];
        const range = (from: number, to: number): RoomEvent[] => server.slice(Math.max(0, from - 1), Math.max(0, to));
        const { channel, host } = live(0);
        let pendingJoin = false;
        for (const s of steps) {
          switch (s.t) {
            case "grow":
              for (let i = 0; i < s.n; i += 1) {
                const seq = server.length + 1;
                server.push(seq % 7 === 0 ? event(seq, { kind: "held_draft" }) : event(seq));
              }
              break;
            case "deliver": {
              const frame = server[server.length - 1 - s.back];
              if (frame !== undefined) channel.receiveFrame(frame);
              break;
            }
            case "connect":
              channel.connect();
              pendingJoin = true;
              break;
            case "reply": {
              if (!pendingJoin) break;
              pendingJoin = false;
              const after = host.joins.at(-1)?.afterSeq ?? 0;
              const turns = [0, 1, 2, 3].filter((i) => channel.activeTurns.has(turnKey("r", `t${String(i)}`))).map(fuzzRef);
              if (s.snapshot || server.length - after > 500) {
                channel.applyJoinReply(snapshot(server.length, { recent_events: range(server.length - 599, server.length), active_turns: turns }));
              } else {
                channel.applyJoinReply({ mode: "delta", cut_seq: server.length, redaction_version: 0, active_turns: turns, events: range(after + 1, server.length) });
              }
              break;
            }
            case "gap": {
              channel.gapTimerFired();
              const fetch = host.fetches.pop();
              if (fetch === undefined) break;
              if (s.ok) channel.applyCatchUp(range(fetch.afterSeq + 1, fetch.toSeq));
              else channel.catchUpFailed();
              break;
            }
            case "start":
              channel.receiveTurnStarted(fuzzRef(s.turn));
              break;
            case "end":
              channel.receiveTurnEnded(fuzzRef(s.turn));
              break;
            case "delta":
              channel.receiveTokenDelta({ ...fuzzRef(s.turn), chunk_seq: s.chunk, text: "x".repeat(s.size) });
              break;
            case "hidden":
              channel.setHidden(s.on);
              break;
            case "page": {
              const first = channel.entries[0]?.seq ?? 1;
              const last = channel.entries.at(-1)?.seq ?? 0;
              if (s.older) channel.prependHistory(range(first - 100, first - 1));
              else channel.appendHistory(range(last + 1, last + 100));
              break;
            }
            case "flush":
              channel.takeDirtyStreams();
              break;
          }
          if (channel.phase === "joining") pendingJoin = true;
          expect(channel.entries.length).toBeLessThanOrEqual(WINDOW_MAX_EVENTS);
          expect(channel.pendingOutOfOrder.size).toBeLessThanOrEqual(OUT_OF_ORDER_CAP + 1);
          expect(channel.hiddenBufferedBytes()).toBeLessThanOrEqual(HIDDEN_BUFFER_CAP_BYTES);
          expect(channel.contiguousSeq).toBeLessThanOrEqual(server.length);
          for (const entry of channel.entries) expect(entry.key).toBe(server[entry.seq - 1]?.id);
          for (const key of channel.streamingBuffers.keys()) {
            expect(channel.activeTurns.has(key)).toBe(true);
            expect(channel.finalizedTurns.has(key)).toBe(false);
          }
          if (channel.phase === "live") expectContiguousWindow(channel);
        }
      }),
      RUNS,
    );
  });
});
