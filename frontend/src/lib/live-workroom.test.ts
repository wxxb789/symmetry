import { describe, expect, it } from "vitest";
import type { EventsPage, SequencedFrame } from "./contract.ts";
import type { HistoryDirection } from "./live-workroom.ts";
import type { RowModel } from "./workroom-store.ts";
import { turnKey } from "./workroom-channel.ts";
import { createNodeRoom, type NodeRoom, type SentHistory, type TestRoom, type TestRoomOptions } from "../test-support/room.ts";
import { delta, message, messages, roomEvent, snapshot, stateUpdate, TURN, type SnapshotOptions } from "../test-support/wire.ts";
import { fixtureEventId } from "../workroom/fixture-data.ts";

const KEY = turnKey(TURN.run_id, TURN.turn_id);
const STREAM = `stream:${KEY}`;
const chunk = (chunkSeq: number, text: string) => ({ ...TURN, chunk_seq: chunkSeq, text });

/** A manually served room that has applied one snapshot. */
function joinedRoom(options: SnapshotOptions = {}, room: TestRoomOptions = {}): NodeRoom {
  const test = createNodeRoom({ serve: "manual", ...room });
  test.room.server.joined(snapshot({ roomSeq: 3, ...options }));
  return test;
}

const rows = ({ room }: TestRoom): RowModel[] => room.view.keys().flatMap((key) => room.view.row(key) ?? []);
const kinds = (test: TestRoom): string[] => rows(test).map((row) => row.kind);
const read = ({ sent }: TestRoom, index = 0): SentHistory => {
  const request = sent.history[index];
  if (request === undefined) throw new Error(`no history read ${String(index)}`);
  return request;
};
const seqs = (test: TestRoom): number[] => test.room.view.entries().map((entry) => entry.seq);
const range = (from: number, to: number): number[] => Array.from({ length: to - from + 1 }, (_, index) => from + index);

describe("connection", () => {
  it("goes connecting, live, offline, and takes no frames until it rejoins", () => {
    const test = createNodeRoom({ serve: "manual" });
    const { server } = test.room;
    expect(test.room.state()).toBe("connecting");
    expect(server.joined(snapshot({ roomSeq: 3 }))).toBe(true);
    expect(test.room.state()).toBe("live");

    server.lost();
    expect(test.room.state()).toBe("offline");
    server.frame(message(4));
    expect(seqs(test)).toEqual([1, 2, 3]);

    server.connecting();
    expect(test.room.state()).toBe("connecting");
    server.rejoin();
    expect(test.sent.joins.at(-1)).toEqual({ afterSeq: 3, redactionVersion: 0 });
    expect(server.joined(delta({ roomSeq: 4, stateVersion: 2, events: [message(4)] }))).toBe(true);
    expect(test.room.state()).toBe("live");
    expect(seqs(test)).toEqual([1, 2, 3, 4]);
  });

  it("does not report live for a join reply that forces a snapshot pull", () => {
    const test = joinedRoom();
    test.room.server.lost();
    test.room.server.rejoin();
    expect(test.room.server.joined(delta({ roomSeq: 5, events: [message(5)] }))).toBe(false);
    expect(test.room.state()).toBe("offline");
    expect(test.sent.snapshotPulls).toBe(1);
  });
});

describe("view", () => {
  it("tells an unloaded room from an authoritatively empty one", () => {
    const test = createNodeRoom({ serve: "manual" });
    expect(test.room.view.activeRuns()).toBeUndefined();
    expect(test.room.view.pendingApprovals()).toBeUndefined();
    test.room.server.joined(snapshot());
    expect(test.room.view.activeRuns()).toEqual([]);
    expect(test.room.view.pendingApprovals()).toEqual([]);
  });

  it("shows every transport report as soon as it returns: rows, previews and panels", () => {
    const test = joinedRoom();
    const { server, view, commands } = test.room;
    server.turnStarted({ ...TURN, room_seq: 3, state_version: 2, redaction_version: 0 });
    server.tokenDelta(chunk(1, "typing"));
    expect(view.row(STREAM)).toMatchObject({ kind: "stream", runId: TURN.run_id, incomplete: false });
    expect(view.streamText[KEY]).toBeUndefined();
    test.frame();
    expect(view.streamText[KEY]).toBe("typing");
    server.tokenDelta(chunk(3, "lost one"));
    expect(view.row(STREAM)).toMatchObject({ incomplete: true });

    const id = commands.postMessage("mine");
    expect(kinds(test)).toEqual(["event", "event", "event", "stream", "pending"]);
    server.frame(message(4, "mine", { client_msg_id: id }));
    expect(kinds(test)).toEqual(["event", "event", "event", "event", "stream"]);

    server.turnEnded({ ...TURN, outcome: "completed" });
    expect(view.row(STREAM)).toBeUndefined();
    expect(view.streamText[KEY]).toBeUndefined();
    expect(view.activeTurnCount()).toBe(0);

    const plan = [{ item_key: "a", title: "A", state: "done" as const, ordinal: 0 }];
    server.stateUpdated(stateUpdate({ roomSeq: 4, stateVersion: 3, plan }));
    expect(view.plan()).toEqual(plan);
    expect(view.driver()?.driver_revision).toBe(1);

    server.frame(roomEvent(5, "redaction_applied", { target_event_id: fixtureEventId(1), target_seq: 1, redaction_version: 1 }));
    expect(rows(test)[0]).toMatchObject({ kind: "tombstone", seq: 1 });
  });

  it("previews only listed turns and replaces the preview with the finalizing event", () => {
    const test = joinedRoom();
    test.room.server.tokenDelta(chunk(1, "unlisted"));
    expect(test.room.view.row(STREAM)).toBeUndefined();

    test.room.server.stateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 2, activeTurns: [TURN] }));
    test.room.server.tokenDelta(chunk(1, "draft"));
    test.room.server.frame(message(4, "final", { author_kind: "agent", source_run_id: TURN.run_id, source_turn_id: TURN.turn_id }));
    test.frame();
    expect(kinds(test)).toEqual(["event", "event", "event", "event"]);
    expect(Object.keys(test.room.view.streamText)).toEqual([]);
  });

  it.each<[string, (test: TestRoom) => void]>([
    ["a gap", (test) => test.room.server.frame(message(9))],
    ["an undecodable frame", (test) => test.room.server.undecodable()],
    ["a redaction jump", (test) => test.room.server.stateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 2, redactionVersion: 1 }))],
  ])("shows nothing from %s until the replacement snapshot lands", (_name, trigger) => {
    const test = joinedRoom({ activeTurns: [TURN] });
    test.room.server.tokenDelta(chunk(1, "draft"));
    test.frame();
    trigger(test);
    expect(test.room.view.keys()).toEqual([]);
    expect(Object.keys(test.room.view.streamText)).toEqual([]);
    expect(test.sent.snapshotPulls).toBe(1);

    test.room.server.joined(snapshot({ roomSeq: 9, redactionVersion: 1 }));
    expect(seqs(test)).toEqual(range(1, 9));
  });
});

describe("page visibility", () => {
  it("holds stream previews while the page is hidden, and shows them on return", () => {
    const test = joinedRoom({ activeTurns: [TURN] });
    const show = (visibility: DocumentVisibilityState): void => {
      test.page.visibilityState = visibility;
      test.page.dispatchEvent(new Event("visibilitychange"));
    };
    show("hidden");
    test.room.server.tokenDelta(chunk(1, "while away"));
    test.frame();
    expect(test.room.diagnostics().hidden).toBe(true);
    expect(test.room.view.streamText[KEY]).toBeUndefined();

    show("visible");
    test.frame();
    expect(test.room.view.streamText[KEY]).toBe("while away");
  });
});

/** A room at seq 500 whose window holds the newest hundred events, read at redaction version 1. */
const longRoom = () => joinedRoom({ roomSeq: 500, events: messages(401, 500), redactionVersion: 1 });
const page = (events: readonly SequencedFrame[], redactionVersion = 1): EventsPage => ({ events: [...events], redaction_version: redactionVersion });

describe("history paging", () => {
  it.each<[string, HistoryDirection, number, number]>([
    ["older", "older", 301, 400],
    ["newer", "newer", 501, 600],
    ["tail", "tail", 401, 500],
    ["around a seq", { around: 250 }, 150, 350],
    ["around a seq near the head", { around: 450 }, 350, 500],
  ])("reads the %s range", (_name, direction, fromSeq, toSeq) => {
    const test = longRoom();
    void test.room.page(direction);
    expect(test.sent.history).toMatchObject([{ fromSeq, toSeq }]);
  });

  it.each<[string, SnapshotOptions, HistoryDirection]>([
    ["older than the first event", { roomSeq: 3 }, "older"],
    ["the tail of an empty room", { roomSeq: 0 }, "tail"],
    ["around a seq past the head", { roomSeq: 3 }, { around: 500 }],
  ])("reads nothing %s", async (_name, options, direction) => {
    const test = joinedRoom(options);
    await expect(test.room.page(direction)).resolves.toBe(false);
    expect(test.sent.history).toEqual([]);
  });

  it("applies a read to the window", async () => {
    const test = longRoom();
    const moved = test.room.page("older");
    read(test).respond(page(messages(301, 400)));
    await expect(moved).resolves.toBe(true);
    expect(seqs(test)).toEqual(range(301, 500));
  });

  it.each<[string, (test: TestRoom, caller: AbortController) => void]>([
    ["the read is unavailable", (test) => read(test).respond(null)],
    [
      "the caller aborts",
      (test, caller) => {
        caller.abort();
        read(test).respond(page(messages(301, 400)));
      },
    ],
    [
      "the room is disposed",
      (test) => {
        test.room.dispose();
        read(test).respond(page(messages(301, 400)));
      },
    ],
  ])("applies nothing when %s", async (_name, interrupt) => {
    const test = longRoom();
    const caller = new AbortController();
    const moved = test.room.page("older", caller.signal);
    interrupt(test, caller);
    await expect(moved).resolves.toBe(false);
    expect(seqs(test)).toEqual(range(401, 500));
  });

  it.each([
    ["discards a page read at an older redaction version", 0, 0],
    ["replaces the room by snapshot for a page read at a newer redaction version", 2, 1],
  ])("%s", async (_name, version, pulls) => {
    const test = longRoom();
    const moved = test.room.page("older");
    read(test).respond(page([message(400, "pre-redaction body")], version));
    await expect(moved).resolves.toBe(false);
    expect(test.sent.snapshotPulls).toBe(pulls);
    expect(JSON.stringify(rows(test))).not.toContain("pre-redaction body");
  });

  it("rereads the tail at most three times while live events keep it stale", async () => {
    const test = longRoom();
    const moved = test.room.page("tail");
    for (let attempt = 0; attempt < 3; attempt += 1) {
      const request = read(test, attempt);
      test.room.server.frame(message(501 + attempt));
      request.respond(page(messages(request.fromSeq, request.toSeq)));
      await Promise.resolve();
    }
    await expect(moved).resolves.toBe(false);
    expect(test.sent.history.map((request) => request.toSeq)).toEqual([500, 501, 502]);
  });
});
