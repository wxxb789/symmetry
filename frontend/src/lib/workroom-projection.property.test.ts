import fc from "fast-check";
import { describe, expect, it } from "vitest";
import type { JoinReply, SequencedFrame, TurnRef } from "./contract.ts";
import { turnKey } from "./workroom-channel.ts";
import { createTestRoom } from "../test-support/room.ts";
import { delta, message, roomEvent, RUN_ID, snapshot, stateUpdate, tombstone, type RoomOptions } from "../test-support/wire.ts";
import { fixtureEventId } from "../workroom/fixture-data.ts";

const TOTAL = 16;
const TURNS: readonly { readonly ref: TurnRef; readonly finalSeq: number }[] = [
  { ref: { run_id: RUN_ID, turn_id: "a" }, finalSeq: 6 },
  { ref: { run_id: RUN_ID, turn_id: "b" }, finalSeq: 12 },
];
/** The event at `seq` redacts the message at `target`, raising the room to `version`. */
const REDACTIONS = [
  { seq: 10, target: 2, version: 1 },
  { seq: 14, target: 8, version: 2 },
] as const;
const secret = (seq: number): string => `SECRET-${String(seq)}`;

function original(seq: number): SequencedFrame {
  const redaction = REDACTIONS.find((entry) => entry.seq === seq);
  if (redaction !== undefined) {
    const { target, version } = redaction;
    return roomEvent(seq, "redaction_applied", { target_event_id: fixtureEventId(target), target_seq: target, redaction_version: version });
  }
  const turn = TURNS.find((entry) => entry.finalSeq === seq)?.ref;
  const source = turn === undefined ? {} : { author_kind: "agent" as const, source_run_id: turn.run_id, source_turn_id: turn.turn_id };
  return message(seq, REDACTIONS.some((entry) => entry.target === seq) ? secret(seq) : `body ${String(seq)}`, source);
}

// Control's authoritative room once `head` events are committed.
const frameAt = (seq: number, head: number): SequencedFrame =>
  REDACTIONS.some((entry) => entry.target === seq && entry.seq <= head) ? tombstone(seq, seq) : original(seq);
const framesAt = (from: number, head: number): SequencedFrame[] =>
  Array.from({ length: head - from + 1 }, (_, index) => frameAt(from + index, head));
const planAt = (head: number) => [{ item_key: "k", title: `plan ${String(head)}`, state: "pending" as const, ordinal: 0 }];
const roomAt = (head: number): RoomOptions => ({
  roomSeq: head,
  stateVersion: head + 1,
  redactionVersion: REDACTIONS.filter((entry) => entry.seq <= head).length,
  activeTurns: TURNS.filter((turn) => turn.finalSeq > head).map((turn) => turn.ref),
  plan: planAt(head),
});
const turnAt = (index: number): TurnRef => {
  const entry = TURNS[index];
  if (entry === undefined) throw new Error(`no turn ${String(index)}`);
  return entry.ref;
};
const snapshotAt = (head: number): JoinReply => snapshot({
  ...roomAt(head),
  events: framesAt(1, head),
  finalizedTurns: TURNS.filter((turn) => turn.finalSeq <= head).map((turn) => turn.ref),
});

type Op =
  | { readonly t: "commit"; readonly count: number; readonly lost: boolean }
  | { readonly t: "frames"; readonly frames: readonly { readonly back: number; readonly stale: boolean }[] }
  | { readonly t: "state"; readonly back: number }
  | { readonly t: "started"; readonly turn: number }
  | { readonly t: "ended"; readonly turn: number }
  | { readonly t: "chunk"; readonly turn: number; readonly chunk: number }
  | { readonly t: "undecodable"; readonly pullFails: boolean }
  | { readonly t: "reconnect"; readonly during: number };

const lag = fc.nat({ max: 5 });
const turn = fc.nat({ max: 1 });
const op: fc.Arbitrary<Op> = fc.oneof(
  { weight: 3, arbitrary: fc.record({ t: fc.constant("commit" as const), count: fc.integer({ min: 1, max: 4 }), lost: fc.boolean() }) },
  {
    weight: 4,
    arbitrary: fc.record({
      t: fc.constant("frames" as const),
      frames: fc.array(fc.record({ back: lag, stale: fc.boolean() }), { minLength: 1, maxLength: 4 }),
    }),
  },
  { weight: 2, arbitrary: fc.record({ t: fc.constant("state" as const), back: lag }) },
  { weight: 1, arbitrary: fc.record({ t: fc.constant("started" as const), turn }) },
  { weight: 1, arbitrary: fc.record({ t: fc.constant("ended" as const), turn }) },
  { weight: 3, arbitrary: fc.record({ t: fc.constant("chunk" as const), turn, chunk: fc.integer({ min: 1, max: 4 }) }) },
  { weight: 1, arbitrary: fc.record({ t: fc.constant("undecodable" as const), pullFails: fc.boolean() }) },
  { weight: 2, arbitrary: fc.record({ t: fc.constant("reconnect" as const), during: fc.nat({ max: 3 }) }) },
);

function run(ops: readonly Op[]): void {
  const { room, sent, frame } = createTestRoom({ serve: "manual" });
  const { server, view } = room;
  let head = 0;
  let pulls = 0;
  let shownPlan = 0;
  const ended = new Set<string>();
  server.joined(snapshotAt(head));

  const answerPull = (): void => {
    if (sent.snapshotPulls === pulls) return;
    expect(sent.snapshotPulls).toBe(pulls + 1);
    expect(view.keys()).toEqual([]);
    pulls = sent.snapshotPulls;
    server.joined(snapshotAt(head));
  };
  const rejoin = (during: number): void => {
    server.lost();
    server.rejoin();
    const { afterSeq = 0, redactionVersion = 0 } = sent.joins.at(-1) ?? {};
    for (let seq = Math.max(1, head - during + 1); seq <= head; seq += 1) server.frame(frameAt(seq, head));
    const warm = afterSeq > 0 && redactionVersion === roomAt(head).redactionVersion;
    server.joined(warm ? delta({ ...roomAt(head), events: afterSeq < head ? framesAt(afterSeq + 1, head) : [] }) : snapshotAt(head));
  };
  const check = (): void => {
    frame();
    const { phase, roomSeq, redactionVersion } = room.diagnostics();
    expect(phase).toBe("live");
    // The projection never moves backwards, whatever order states arrive in.
    const plan = Number(view.plan()[0]?.title.split(" ")[1]);
    expect(plan).toBeGreaterThanOrEqual(shownPlan);
    shownPlan = plan;
    expect(roomSeq).toBeLessThanOrEqual(head);
    const entries = view.entries();
    expect(entries.map((entry) => entry.seq)).toEqual(Array.from({ length: roomSeq }, (_, index) => index + 1));
    const tombstoned = REDACTIONS.filter((entry) => entry.version <= redactionVersion).map((entry) => entry.target);
    expect(entries.filter((entry) => entry.type === "tombstone").map((entry) => entry.seq)).toEqual(tombstoned);
    const rendered = JSON.stringify([view.keys().map((key) => view.row(key)), view.streamText]);
    for (const seq of tombstoned) expect(rendered).not.toContain(secret(seq));
    const finalized = TURNS.filter((entry) => entry.finalSeq <= roomSeq).map((entry) => turnKey(entry.ref.run_id, entry.ref.turn_id));
    for (const key of finalized) expect(view.row(`stream:${key}`)).toBeUndefined();
    expect(view.keys().slice(0, roomSeq)).toEqual(entries.map((entry) => entry.key));
  };

  for (const next of ops) {
    if (next.t === "commit") {
      // Control broadcasts each committed event unless the delivery is lost.
      for (const until = Math.min(TOTAL, head + next.count); head < until; ) {
        head += 1;
        if (!next.lost) server.frame(frameAt(head, head));
        answerPull();
      }
    }
    else if (next.t === "frames") {
      for (const { back, stale } of next.frames) {
        const seq = head - back;
        if (seq >= 1) server.frame(stale ? original(seq) : frameAt(seq, head));
        answerPull();
      }
    } else if (next.t === "state") server.stateUpdated(stateUpdate(roomAt(Math.max(0, head - next.back))));
    else if (next.t === "started") {
      const { redactionVersion = 0 } = roomAt(head);
      server.turnStarted({ ...turnAt(next.turn), room_seq: head, state_version: head + 1, redaction_version: redactionVersion });
    } else if (next.t === "ended") {
      ended.add(turnAt(next.turn).turn_id);
      server.turnEnded({ ...turnAt(next.turn), outcome: "completed" });
    }
    else if (next.t === "chunk") server.tokenDelta({ ...turnAt(next.turn), chunk_seq: next.chunk, text: `preview ${String(next.chunk)}` });
    else if (next.t === "undecodable") {
      server.undecodable();
      if (next.pullFails) {
        pulls = sent.snapshotPulls;
        rejoin(0);
        expect(sent.joins.at(-1)?.afterSeq).toBe(0);
      }
    } else rejoin(next.during);
    answerPull();
    check();
  }

  // A last reconnect converges on the server, whatever was lost on the way.
  rejoin(0);
  answerPull();
  check();
  expect(room.diagnostics().roomSeq).toBe(head);
  expect(view.plan()).toEqual(planAt(head));
  const active = (roomAt(head).activeTurns ?? []).map((ref) => turnKey(ref.run_id, ref.turn_id));
  // A turn the client saw end stays finalized; every other listed turn is active again.
  const listed = roomAt(head).activeTurns ?? [];
  expect(view.activeTurnCount()).toBeGreaterThanOrEqual(listed.filter((ref) => !ended.has(ref.turn_id)).length);
  expect(view.activeTurnCount()).toBeLessThanOrEqual(active.length);
  for (const key of view.keys()) if (key.startsWith("stream:")) expect(active).toContain(key.slice("stream:".length));
  room.dispose();
}

describe("Workroom projection", () => {
  it("converges on the server room under reordering, duplicates, gaps, previews, reconnects, failed pulls and redactions", () => {
    fc.assert(fc.property(fc.array(op, { minLength: 4, maxLength: 20 }), run), { numRuns: Number(process.env["FC_RUNS"] ?? 100) });
  });
});
