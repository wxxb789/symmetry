import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { HIDDEN_BUFFER_CAP_BYTES, HIDDEN_BUFFER_MAX_CHUNKS } from "./hidden-buffers.ts";
import {
  OUT_OF_ORDER_CAP,
  WINDOW_MAX_BYTES,
  WINDOW_MAX_EVENTS,
  WorkroomChannel,
  turnKey,
  type ChannelHost,
} from "./workroom-channel.ts";
import type { DriverState, EventsPage, JoinDelta, JoinSnapshot, RoomEvent, SequencedFrame, TurnRef } from "./wire-schemas.ts";

const RUNS = { numRuns: 1000 };

/** A history page as `GET .../events` returns it: frames plus the redaction version the server read them at. */
const pageOf = (events: readonly SequencedFrame[], redactionVersion = 0): EventsPage => ({ events: [...events], redaction_version: redactionVersion });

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
  fetchSwitch(): void {
    // Switch readback is covered in workroom-channel-r5.test.ts.
  }
}

const DRIVER: DriverState = { driver_user_id: "alice", driver_revision: 1, execution_mode: "gdd", mode_generation: 1 };

function event(seq: number, extra: Partial<RoomEvent> = {}): RoomEvent {
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: "w1",
    seq,
    id: `e${String(seq)}`,
    kind: "message",
    author_kind: "user",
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
    // Observe the map at every insert: it must reset at capacity, never hold cap + 1 first.
    let peak = 0;
    const insert = channel.pendingOutOfOrder.set.bind(channel.pendingOutOfOrder);
    channel.pendingOutOfOrder.set = (seq, frame) => {
      const result = insert(seq, frame);
      peak = Math.max(peak, channel.pendingOutOfOrder.size);
      return result;
    };
    for (let seq = 3; seq < 3 + OUT_OF_ORDER_CAP; seq += 1) channel.receiveFrame(event(seq));
    expect(channel.pendingOutOfOrder.size).toBe(OUT_OF_ORDER_CAP);
    channel.receiveFrame(event(3));
    expect(channel.phase).toBe("live");
    channel.receiveFrame(event(3 + OUT_OF_ORDER_CAP));
    expect(peak).toBe(OUT_OF_ORDER_CAP);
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
          if (page.older) channel.prependHistory(pageOf(history(first - page.size, first - 1)), channel.historyTicket());
          else channel.appendHistory(pageOf(history(last + 1, last + page.size)), channel.historyTicket());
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
            expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "partial " })).toBe("applied");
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
            const outcome = channel.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "x" });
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
        expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "a" })).toBe("applied");
        channel.receiveFrame(event(2, { kind, author_kind: "agent", source_run_id: "r1", source_turn_id: "t1" }));
        expect(channel.streamingBuffers.size).toBe(0);
        if (reconnect) {
          channel.connect();
          // A stale server view still listing the turn cannot resurrect it.
          channel.applyJoinReply({ mode: "delta", cut_seq: 2, redaction_version: 0, active_turns: [ref], events: [] });
        }
        expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "late" })).toBe("finalized");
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
  | { t: "reject"; id: number; error: "driver_revision_mismatch" | "mode_generation_mismatch" };

const stepArb: fc.Arbitrary<Step> = fc.oneof(
  fc.record({ t: fc.constant("begin" as const), id: fc.nat(4), kind: fc.constantFrom("take_driver" as const, "pause_takeover" as const) }),
  fc.record({
    t: fc.constant("accept" as const),
    id: fc.nat(4),
    outcome: fc.constantFrom("superseded" as const, "potentially_issued" as const, "already_issued" as const, "unknown_needs_readback" as const, null),
  }),
  fc.record({ t: fc.constant("reject" as const), id: fc.nat(4), error: fc.constantFrom("driver_revision_mismatch" as const, "mode_generation_mismatch" as const) }),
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
            const driver: DriverState = { ...DRIVER, driver_user_id: "bob", driver_revision: revision, execution_mode: "interactive" };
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
        const first = channel.beginCommand("post_message", "m1", { body: "hello" });
        for (let i = 1; i < begins; i += 1) expect(channel.beginCommand("post_message", "m1", { body: "hello" })).toBe(first);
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
          channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "v" });
          channel.takeDirtyStreams();
          channel.setHidden(true);
          let total = 0;
          let expected = "v";
          sizes.forEach((size, i) => {
            const text = "x".repeat(size);
            channel.receiveTokenDelta({ ...ref, chunk_seq: i + 2, text });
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
    | { t: "tail" }
    | { t: "lost" }
    | { t: "flush" };
  const fuzzStep: fc.Arbitrary<FuzzStep> = fc.oneof(
    fc.record({ t: fc.constant("grow" as const), n: fc.integer({ min: 1, max: 30 }) }),
    fc.record({ t: fc.constant("deliver" as const), back: fc.nat(40) }),
    fc.constant({ t: "connect" as const }),
    fc.record({ t: fc.constant("reply" as const), snapshot: fc.boolean() }),
    fc.record({ t: fc.constant("gap" as const), ok: fc.boolean() }),
    fc.record({ t: fc.constantFrom("start" as const, "end" as const), turn: fc.nat(3) }),
    fc.record({ t: fc.constant("delta" as const), turn: fc.nat(3), chunk: fc.integer({ min: 1, max: 30 }), size: fc.constantFrom(8, 4096, 70_000) }),
    fc.record({ t: fc.constant("hidden" as const), on: fc.boolean() }),
    fc.record({ t: fc.constant("page" as const), older: fc.boolean() }),
    fc.constant({ t: "tail" as const }),
    fc.constant({ t: "lost" as const }),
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
              if (s.older) channel.prependHistory(pageOf(range(first - 100, first - 1), channel.redactionVersion), channel.historyTicket());
              else channel.appendHistory(pageOf(range(last + 1, last + 100), channel.redactionVersion), channel.historyTicket());
              break;
            }
            case "tail":
              channel.replaceWindow(pageOf(range(channel.contiguousSeq - 99, channel.contiguousSeq), channel.redactionVersion), channel.historyTicket());
              break;
            case "lost":
              channel.connectionLost();
              pendingJoin = false;
              break;
            case "flush":
              channel.takeDirtyStreams();
              break;
          }
          if (channel.phase === "joining") pendingJoin = true;
          expect(channel.entries.length).toBeLessThanOrEqual(WINDOW_MAX_EVENTS);
          expect(channel.pendingOutOfOrder.size).toBeLessThanOrEqual(OUT_OF_ORDER_CAP);
          expect(channel.hiddenBufferedBytes()).toBeLessThanOrEqual(HIDDEN_BUFFER_CAP_BYTES);
          expect(channel.hiddenBufferedChunks()).toBeLessThanOrEqual(HIDDEN_BUFFER_MAX_CHUNKS);
          expect(channel.windowBytes).toBe(channel.entries.reduce((sum, entry) => sum + entry.bytes, 0));
          expect(channel.windowBytes).toBeLessThanOrEqual(WINDOW_MAX_BYTES);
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

const room = (from: number, to: number): RoomEvent[] => Array.from({ length: to - from + 1 }, (_, i) => event(from + i));

describe("WorkroomChannel history tickets", () => {
  it("refetches a page that raced an out-of-window redaction instead of resurrecting the quarantined payload", () => {
    const { channel } = live(0, { cut_seq: 1000, recent_events: room(401, 1000) });
    channel.setFollowTail(false);
    const ticket = channel.historyTicket();
    // e350 is quarantined while it is outside the window; the page below was generated before that.
    channel.receiveFrame(event(1001, { kind: "redaction_applied", payload: { target_event_id: "e350", target_seq: 350, redaction_version: 1 } }));
    expect(channel.entries[0]?.seq).toBe(401);
    expect(channel.prependHistory(pageOf(room(301, 400)), ticket)).toBe("refetch");
    expect(channel.entries[0]?.seq).toBe(401);
    const refetched: SequencedFrame[] = room(301, 400).map((frame) =>
      frame.seq === 350 ? { seq: 350, kind: "quarantined_tombstone", redacted_event_id: "e350" } : frame,
    );
    expect(channel.prependHistory(pageOf(refetched, 1), channel.historyTicket())).toBe("applied");
    const victim = channel.entries.find((entry) => entry.seq === 350);
    expect(victim?.type).toBe("tombstone");
  });

  it("refetches a page requested under an earlier join, even after a warm rejoin with an empty delta", () => {
    const { channel } = live(0, { cut_seq: 1000, recent_events: room(401, 1000) });
    channel.setFollowTail(false);
    const ticket = channel.historyTicket();
    channel.connectionLost();
    channel.connect();
    channel.applyJoinReply({ mode: "delta", cut_seq: 1000, redaction_version: 0, active_turns: [], events: [] });
    expect(channel.phase).toBe("live");
    // Same window and redaction version, but the page belongs to the pre-rejoin attempt.
    expect(channel.prependHistory(pageOf(room(301, 400)), ticket)).toBe("refetch");
    expect(channel.entries[0]?.seq).toBe(401);
    expect(channel.prependHistory(pageOf(room(301, 400)), channel.historyTicket())).toBe("applied");
  });

  it("refetches a page the server read under an older redaction version than the client already holds", () => {
    const { channel } = live(0, { cut_seq: 1000, recent_events: room(401, 1000) });
    channel.setFollowTail(false);
    // e350 (outside the window) was quarantined before this request was even issued.
    channel.receiveFrame(event(1001, { kind: "redaction_applied", payload: { target_event_id: "e350", target_seq: 350, redaction_version: 1 } }));
    const ticket = channel.historyTicket();
    expect(ticket.redactionVersion).toBe(1);
    // A lagging read still carries e350's payload under redaction version 0.
    expect(channel.prependHistory(pageOf(room(301, 400), 0), ticket)).toBe("refetch");
    expect(channel.entries.some((entry) => entry.seq === 350)).toBe(false);
    const current: SequencedFrame[] = room(301, 400).map((frame) =>
      frame.seq === 350 ? { seq: 350, kind: "quarantined_tombstone", redacted_event_id: "e350" } : frame,
    );
    expect(channel.prependHistory(pageOf(current, 1), ticket)).toBe("applied");
    expect(channel.entries.find((entry) => entry.seq === 350)?.type).toBe("tombstone");
  });

  it("refetches a lagging read older than a history page already applied ahead of the live redaction", () => {
    const { channel } = live(0, { cut_seq: 1000, recent_events: room(401, 1000) });
    // e950 is quarantined (version 1) on the server; the live redaction event has not arrived yet.
    const redacted: SequencedFrame[] = room(901, 1000).map((frame) =>
      frame.seq === 950 ? { seq: 950, kind: "quarantined_tombstone", redacted_event_id: "e950" } : frame,
    );
    expect(channel.replaceWindow(pageOf(redacted, 1), channel.historyTicket())).toBe("applied");
    expect(channel.redactionVersion).toBe(0);
    expect(channel.entries.find((entry) => entry.seq === 950)?.type).toBe("tombstone");
    // A lagging replica still serves version 0 under the next current ticket: it must not reinstall e950.
    expect(channel.replaceWindow(pageOf(room(901, 1000), 0), channel.historyTicket())).toBe("refetch");
    expect(channel.entries.find((entry) => entry.seq === 950)?.type).toBe("tombstone");
    expect(channel.replaceWindow(pageOf(redacted, 1), channel.historyTicket())).toBe("applied");
    // The sequenced redaction then arrives and the join cursor advances only now.
    channel.receiveFrame(event(1001, { kind: "redaction_applied", payload: { target_event_id: "e950", target_seq: 950, redaction_version: 1 } }));
    expect(channel.redactionVersion).toBe(1);
    expect(channel.entries.find((entry) => entry.seq === 950)?.type).toBe("tombstone");
  });

  it("discards a page issued against a window that a snapshot or jump has since replaced", () => {
    const { channel } = live(0, { cut_seq: 1000, recent_events: room(401, 1000) });
    const ticket = channel.historyTicket();
    expect(channel.replaceWindow(pageOf(room(1, 100)), channel.historyTicket())).toBe("applied");
    expect(channel.appendHistory(pageOf(room(101, 200)), ticket)).toBe("stale");
    expect(channel.entries.at(-1)?.seq).toBe(100);
    channel.connect();
    expect(channel.prependHistory(pageOf(room(1, 99)), channel.historyTicket())).toBe("stale");
  });

  it("jumps from a paged-away window to the live tail without a warm reconnect", () => {
    const { channel, host } = live(0, { cut_seq: 2000, recent_events: room(1401, 2000) });
    expect(channel.replaceWindow(pageOf(room(100, 300)), channel.historyTicket())).toBe("applied");
    expect(channel.hasNewer).toBe(true);
    expect(channel.followTail).toBe(false);
    // Live frames keep advancing the watermark but not the paged-away window.
    channel.receiveFrame(event(2001));
    expect(channel.entries.at(-1)?.seq).toBe(300);
    const joins = host.joins.length;
    expect(channel.replaceWindow(pageOf(room(1901, 2000)), channel.historyTicket())).toBe("applied");
    expect(channel.hasNewer).toBe(true);
    expect(channel.replaceWindow(pageOf(room(1902, 2001)), channel.historyTicket())).toBe("applied");
    expect(channel.hasNewer).toBe(false);
    expect(channel.followTail).toBe(true);
    expect(channel.entries.at(-1)?.seq).toBe(2001);
    expect(host.joins.length).toBe(joins);
    channel.receiveFrame(event(2002));
    expect(channel.entries.at(-1)?.seq).toBe(2002);
  });
});

describe("WorkroomChannel byte bounds", () => {
  it("counts every retained payload field and keeps heterogeneous large payloads under 8 MB", () => {
    const payloadArb = fc.oneof(
      fc.integer({ min: 16 * 1024, max: 96 * 1024 }).map((n) => ({ kind: "message" as const, payload: { body: "m".repeat(n) } })),
      fc.integer({ min: 10, max: 64 }).map((n) => ({ kind: "plan_updated" as const, payload: { steps: Array.from({ length: n }, () => "s".repeat(1500)), done: 0 } })),
      fc.integer({ min: 16 * 1024, max: 96 * 1024 }).map((n) => ({ kind: "contract_updated" as const, payload: { clauses: { nested: [{ text: "c".repeat(n) }] } } })),
    );
    fc.assert(
      fc.property(fc.array(payloadArb, { minLength: 1, maxLength: 220 }), (payloads) => {
        const { channel } = live(0);
        payloads.forEach((extra, i) => channel.receiveFrame(event(i + 1, extra)));
        expect(channel.contiguousSeq).toBe(payloads.length);
        expect(channel.windowBytes).toBeLessThanOrEqual(WINDOW_MAX_BYTES);
        expect(channel.windowBytes).toBe(channel.entries.reduce((sum, entry) => sum + entry.bytes, 0));
        for (const entry of channel.entries) {
          if (entry.type === "event") expect(entry.bytes).toBeGreaterThan(new TextEncoder().encode(JSON.stringify(entry.event)).length);
        }
        expectContiguousWindow(channel);
      }),
      { numRuns: 25 },
    );
  });

  it("stops growing the reorder queue once a hidden gap has made a snapshot due", () => {
    const { channel, host } = live(3);
    channel.setHidden(true);
    for (let seq = 5; seq < 5005; seq += 1) {
      channel.receiveFrame(event(seq));
      expect(channel.pendingOutOfOrder.size).toBe(0);
    }
    expect(channel.needsSnapshotOnVisible).toBe(true);
    expect(channel.contiguousSeq).toBe(3);
    expect(host.joins).toHaveLength(1);
    channel.setHidden(false);
    expect(host.joins.at(-1)?.afterSeq).toBe(0);
  });

  it("bounds aggregate hidden bytes and chunks across turns; empty deltas hold nothing", () => {
    const refs = [0, 1, 2].map((i) => ({ run_id: "r", turn_id: `t${String(i)}` }));
    const { channel } = live(1, { active_turns: refs });
    channel.setHidden(true);
    for (let chunk = 1; chunk <= 5000; chunk += 1) {
      for (const ref of refs) expect(channel.receiveTokenDelta({ ...ref, chunk_seq: chunk, text: "" })).toBe("coalesced");
    }
    expect(channel.hiddenBufferedChunks()).toBe(0);
    expect(channel.hiddenBufferedBytes()).toBe(0);
    let overflowed = false;
    for (let chunk = 5001; chunk <= 7000 && !overflowed; chunk += 1) {
      for (const ref of refs) overflowed ||= channel.receiveTokenDelta({ ...ref, chunk_seq: chunk, text: "y" }) === "overflow";
      expect(channel.hiddenBufferedChunks()).toBeLessThanOrEqual(HIDDEN_BUFFER_MAX_CHUNKS);
      expect(channel.hiddenBufferedBytes()).toBeLessThanOrEqual(HIDDEN_BUFFER_CAP_BYTES);
    }
    expect(overflowed).toBe(true);
    expect(channel.needsSnapshotOnVisible).toBe(true);
    expect(channel.hiddenBufferedChunks()).toBe(0);
  });
});

describe("WorkroomChannel stream continuity", () => {
  const ref = { run_id: "r", turn_id: "t" };
  const key = turnKey("r", "t");

  it("never glues chunks across a gap and holds the stream until its final event", () => {
    const { channel } = live(1, { active_turns: [ref] });
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "a" })).toBe("applied");
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 3, text: "c" })).toBe("gap");
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "b" })).toBe("gap");
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 4, text: "d" })).toBe("gap");
    expect(channel.streamingBuffers.get(key)).toMatchObject({ text: "a", incomplete: true });
    channel.receiveFrame(event(2, { author_kind: "agent", source_run_id: "r", source_turn_id: "t" }));
    expect(channel.streamingBuffers.has(key)).toBe(false);
  });

  it("marks a stream joined mid-turn incomplete instead of showing a fragment", () => {
    const { channel } = live(1);
    channel.receiveTurnStarted(ref);
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 7, text: "middle" })).toBe("gap");
    expect(channel.streamingBuffers.get(key)).toMatchObject({ text: "", incomplete: true });
  });

  it("does not resume an overflowed hidden stream across the discarded interval after the snapshot", () => {
    const { channel } = live(1, { active_turns: [ref] });
    channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "a" });
    channel.setHidden(true);
    let chunk = 2;
    while (channel.receiveTokenDelta({ ...ref, chunk_seq: chunk, text: "x".repeat(64 * 1024) }) !== "overflow") chunk += 1;
    channel.setHidden(false);
    expect(channel.phase).toBe("joining");
    channel.applyJoinReply(snapshot(1, { active_turns: [ref] }));
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: chunk + 3, text: "z" })).toBe("gap");
    expect(channel.streamingBuffers.get(key)).toMatchObject({ text: "a", incomplete: true });
  });

  it("carries a hidden gap into the visible stream as incomplete", () => {
    const { channel } = live(1, { active_turns: [ref] });
    channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "a" });
    channel.setHidden(true);
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "b" })).toBe("coalesced");
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 4, text: "d" })).toBe("gap");
    channel.setHidden(false);
    expect(channel.streamingBuffers.get(key)).toMatchObject({ text: "ab", incomplete: true });
  });
});

describe("WorkroomChannel transport loss", () => {
  it("ignores frames while disconnected and repairs a missed last event and a silent completion on rejoin", () => {
    const ref = { run_id: "r", turn_id: "t" };
    const { channel, host } = live(3, { active_turns: [ref] });
    channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "partial" });
    channel.connectionLost();
    channel.receiveFrame(event(4));
    expect(channel.contiguousSeq).toBe(3);
    channel.connect();
    expect(host.joins.at(-1)).toEqual({ afterSeq: 3, redactionVersion: 0 });
    channel.applyJoinReply({ mode: "delta", cut_seq: 4, redaction_version: 0, active_turns: [], events: [event(4)] });
    expect(channel.phase).toBe("live");
    expect(channel.contiguousSeq).toBe(4);
    expect(channel.streamingBuffers.size).toBe(0);
  });
});

describe("WorkroomChannel uncertain command outcomes", () => {
  const driver: DriverState = { ...DRIVER, driver_user_id: "bob", driver_revision: 2, execution_mode: "interactive" };

  it("marks a timed-out command unknown and retries it with its original payload", () => {
    const { channel } = live(1);
    channel.beginCommand("pause_takeover", "p1", { expected_mode_generation: 1 });
    channel.commandTimedOut("p1");
    expect(channel.commands.get("p1")?.status).toBe("unknown");
    expect(channel.driver).toEqual(DRIVER);
    const retried = channel.beginCommand("pause_takeover", "p1", { expected_mode_generation: 9 });
    expect(retried).toMatchObject({ status: "pending", payload: { expected_mode_generation: 1 } });
    channel.commandAccepted({ client_msg_id: "p1", status: "accepted", driver, intent_outcome: "already_issued" });
    expect(channel.commands.get("p1")).toMatchObject({ status: "synced", outcome: "already_issued" });
    expect(channel.driver).toEqual(driver);
    channel.commandTimedOut("p1");
    expect(channel.commands.get("p1")?.status).toBe("synced");
  });

  it("settles an unknown command from a late rejection without granting authority", () => {
    const { channel } = live(1);
    channel.beginCommand("take_driver", "d1", { expected_driver_revision: 1 });
    channel.commandTimedOut("d1");
    channel.commandRejected({ client_msg_id: "d1", error: "driver_revision_mismatch" });
    expect(channel.commands.get("d1")).toMatchObject({ status: "rejected", reason: "driver_revision_mismatch" });
    expect(channel.driver).toEqual(DRIVER);
  });

  it("restores a receipt-less post from an earlier mount as unknown and settles it from a replayed event", () => {
    const host = new FakeHost();
    const channel = new WorkroomChannel(host);
    channel.restoreCommand("post_message", "m1", { body: "ship it" });
    expect(channel.commands.get("m1")).toMatchObject({ status: "unknown", body: "ship it" });
    channel.connect();
    channel.applyJoinReply(snapshot(2, { recent_events: [event(1), event(2, { client_msg_id: "m1" })] }));
    expect(channel.commands.get("m1")).toMatchObject({ status: "synced", seq: 2 });
    channel.restoreCommand("post_message", "m1", { body: "ship it" });
    expect(channel.commands.get("m1")?.status).toBe("synced");
  });
});

describe("WorkroomChannel Stage 3 R3 invariants (P1-05, P2-02, P2-03)", () => {
  it("P1-05 & P2-02: empty warm delta reconnect adopts updated worktree_claim and rejects out-of-order room:state_updated", () => {
    const { channel } = live(3, { projection_version: 10, worktree_claim: null });
    expect(channel.worktreeClaim).toBeNull();
    channel.connectionLost();
    channel.connect();
    const newClaim = {
      instance_id: "0193ad10-0000-7000-8000-000000000i01",
      worktree_id: "0193ad10-0000-7000-8000-000000000w01",
      owner_run_id: "0193ad10-0000-7000-8000-000000000r99",
      active_switch_id: null,
      fenced_until_stop_of_run_id: null,
      lock_version: 2,
    };
    channel.applyJoinReply({
      mode: "delta",
      cut_seq: 3,
      redaction_version: 0,
      active_turns: [],
      events: [],
      projection: {
        projection_version: 20,
        worktree_claim: newClaim,
        active_runs: [{ run_id: "0193ad10-0000-7000-8000-000000000r99", access_mode: "writer", state: "running" }],
        gdd_stage: { stage: "review", state: "running", mode_generation: 2, subject_commit_oid: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" },
        plan: [{ item_key: "p1", title: "Step 1", state: "in_progress", ordinal: 0 }],
        diff: null,
        pending_approvals: [],
      },
    });
    expect(channel.worktreeClaim).toEqual(newClaim);
    expect(channel.gddStage?.stage).toBe("review");
    expect(channel.projectionVersion).toBe(20);

    // Out-of-order older `room:state_updated` (projection_version: 15 < 20) MUST be rejected!
    channel.receiveRoomStateUpdated({
      projection_version: 15,
      worktree_claim: null,
      active_runs: [],
      gdd_stage: null,
    });
    expect(channel.worktreeClaim).toEqual(newClaim);
    expect(channel.gddStage?.stage).toBe("review");
    expect(channel.projectionVersion).toBe(20);

    // Newer `room:state_updated` (projection_version: 25) is applied!
    channel.receiveRoomStateUpdated({
      projection_version: 25,
      worktree_claim: null,
      active_runs: [],
      gdd_stage: null,
    });
    expect(channel.worktreeClaim).toBeNull();
    expect(channel.gddStage).toBeNull();
    expect(channel.projectionVersion).toBe(25);
  });

  it("P1-05: tracks switch_id abort and completion independently of detached history window trimming", () => {
    const { channel } = live(0, { cut_seq: 1000, recent_events: room(401, 1000) });
    // Detach viewport to read an earlier history window (seq 1..100)
    expect(channel.replaceWindow(pageOf(room(1, 100)), channel.historyTicket())).toBe("applied");
    expect(channel.hasNewer).toBe(true);
    expect(channel.followTail).toBe(false);

    // Initiate switch A -> aborted while viewport stays on 1..100
    channel.beginCommand("switch_agent", "cmd-sw-a", { from_run_id: "r1", to_agent_profile: "codex" });
    channel.commandAccepted({ client_msg_id: "cmd-sw-a", status: "accepted", seq: 1001, switch_id: "sw-a" });
    channel.receiveFrame(
      event(1001, {
        kind: "system_notice",
        author_kind: "system",
        payload: { notice: "agent_switch_aborted", switch_id: "sw-a", error: "wait_stopped_timeout" },
      }),
    );
    // Frame 1001 was NOT appended to detached viewport 1..100, yet switchProgress tracked it!
    expect(channel.entries.at(-1)?.seq).toBe(100);
    expect(channel.switchProgress.get("sw-a")).toMatchObject({
      switchId: "sw-a",
      status: "aborted",
      error: "wait_stopped_timeout",
    });

    // Initiate switch B -> completed while still detached
    channel.beginCommand("switch_agent", "cmd-sw-b", { from_run_id: "r1", to_agent_profile: "omp" });
    channel.commandAccepted({ client_msg_id: "cmd-sw-b", status: "accepted", seq: 1002, switch_id: "sw-b" });
    channel.receiveFrame(
      event(1002, {
        kind: "switch_receipt",
        author_kind: "system",
        payload: {
          switch_id: "sw-b",
          to_agent_profile: "omp",
          fidelity: { converted: true, installed: true, loaded: true, resumed: true, losses: [] },
        },
      }),
    );
    expect(channel.entries.at(-1)?.seq).toBe(100);
    expect(channel.switchProgress.get("sw-b")).toMatchObject({
      switchId: "sw-b",
      status: "resumed",
    });
  });

  it("P2-03: receiveTurnEnded bumps revision even when zero streaming chunks were ever emitted (silent NO_REPLY)", () => {
    const ref = { run_id: "r-silent", turn_id: "t-silent" };
    const { channel } = live(1, { active_turns: [ref] });
    expect(channel.streamingBuffers.size).toBe(0);
    expect(channel.activeTurns.size).toBe(1);
    const revBefore = channel.revision;
    channel.receiveTurnEnded(ref);
    expect(channel.activeTurns.size).toBe(0);
    expect(channel.revision).toBeGreaterThan(revBefore);
  });

  it("F4: handles token-delta reconnect reset, incarnation ordering, and invalidation", () => {
    const ref = { run_id: "0193ad10-0000-7000-8000-0000000000f4", turn_id: "t-f4" };
    const { channel } = live(1, { active_turns: [ref] });
    const key = turnKey(ref.run_id, ref.turn_id);

    // Incarnation 1 streams chunks 1 and 2
    expect(
      channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "old-1 ", producer_incarnation: 1, reset: true }),
    ).toBe("applied");
    expect(
      channel.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "old-2", producer_incarnation: 1 }),
    ).toBe("applied");
    expect(channel.streamingBuffers.get(key)?.text).toBe("old-1 old-2");

    // Producer reconnects: incarnation 2 restarts at chunk_seq 1 with reset: true
    expect(
      channel.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "new-1 ", producer_incarnation: 2, reset: true }),
    ).toBe("applied");
    expect(channel.streamingBuffers.get(key)?.text).toBe("new-1 ");
    expect(channel.streamingBuffers.get(key)?.lastChunkSeq).toBe(1);

    // Late frame from stale incarnation 1 is dropped as duplicate
    expect(
      channel.receiveTokenDelta({ ...ref, chunk_seq: 3, text: "stale", producer_incarnation: 1 }),
    ).toBe("duplicate");
    expect(channel.streamingBuffers.get(key)?.text).toBe("new-1 ");

    // Incarnation 2 continues normally
    expect(
      channel.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "new-2", producer_incarnation: 2 }),
    ).toBe("applied");
    expect(channel.streamingBuffers.get(key)?.text).toBe("new-1 new-2");

    // Post-settlement invalidation clears tentative text for the turn
    expect(
      channel.receiveTokenDelta({ ...ref, chunk_seq: 3, text: "", producer_incarnation: 2, invalidated: true }),
    ).toBe("invalidated");
    expect(channel.streamingBuffers.has(key)).toBe(false);
  });

  it("F4: marks stream incomplete when the very first chunk received while hidden has a gap", () => {
    const ref = { run_id: "0193ad10-0000-7000-8000-0000000000f5", turn_id: "t-f4-hidden-gap" };
    const { channel } = live(1, { active_turns: [ref] });
    const key = turnKey(ref.run_id, ref.turn_id);
    channel.setHidden(true);
    expect(channel.receiveTokenDelta({ ...ref, chunk_seq: 3, text: "skipped-1-2", producer_incarnation: 1 })).toBe("gap");
    channel.setHidden(false);
    expect(channel.streamingBuffers.get(key)?.incomplete).toBe(true);
  });
});
