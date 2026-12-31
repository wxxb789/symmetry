import { describe, expect, it } from "vitest";
import type { JoinDelta, LatestSwitchProjection, RoomEvent, RoomStateUpdated, SequencedFrame, TurnStarted } from "./contract.ts";
import { FINALIZED_TURNS_CAP, turnKey, WINDOW_MAX_BYTES, WINDOW_MAX_EVENTS, WorkroomChannel } from "./workroom-channel.ts";
import { HIDDEN_BUFFER_CAP_BYTES } from "./hidden-buffers.ts";
import { fixtureEventId } from "../workroom/fixture-data.ts";
import { recordingHost } from "../test-support/room.ts";
import {
  delta,
  message,
  messages,
  roomEvent,
  RUN_ID,
  snapshot,
  stateUpdate,
  TURN,
  uuid,
  type RoomOptions,
  type SnapshotOptions,
} from "../test-support/wire.ts";

const KEY = turnKey(TURN.run_id, TURN.turn_id);
const OTHER = { run_id: RUN_ID, turn_id: "t2" };

/** A channel that has applied its first snapshot; by default three messages with `TURN` active. */
function live(options: SnapshotOptions = {}) {
  const host = recordingHost();
  const channel = new WorkroomChannel(host);
  channel.connect();
  channel.applyJoinReply(snapshot({ roomSeq: 3, activeTurns: [TURN], ...options }));
  return { host, channel };
}

const reconnect = (channel: WorkroomChannel): void => {
  channel.connectionLost();
  channel.connect();
};
const seqs = (channel: WorkroomChannel): number[] => channel.entries.map((entry) => entry.seq);
const range = (from: number, to: number): number[] => Array.from({ length: to - from + 1 }, (_, index) => from + index);
const chunk = (chunkSeq: number, text = `c${String(chunkSeq)}`, turn = TURN) => ({ ...turn, chunk_seq: chunkSeq, text });
const started = (overrides: Partial<TurnStarted> = {}): TurnStarted => ({ ...OTHER, room_seq: 3, state_version: 2, redaction_version: 0, ...overrides });
const text = (channel: WorkroomChannel): string | undefined => channel.streamingBuffers.get(KEY)?.text;
const redaction = (seq: number, targetSeq: number, version: number) =>
  roomEvent(seq, "redaction_applied", { target_event_id: fixtureEventId(targetSeq), target_seq: targetSeq, redaction_version: version });
const fromTurn = (seq: number) => message(seq, "done", { author_kind: "agent", source_run_id: TURN.run_id, source_turn_id: TURN.turn_id });
const switchReceipt = (seq: number) =>
  roomEvent(
    seq,
    "switch_receipt",
    {
      switch_id: uuid(900),
      worktree_id: uuid(901),
      from_run_id: RUN_ID,
      to_agent_profile: "omp",
      stop_proof: { run_id: RUN_ID, claim_id: uuid(902), wait_stopped: true, os_mechanism: "linux_process_group" },
      fidelity: {
        converted: true,
        installed: true,
        loaded: true,
        resumed: true,
        seeded_target_session_id: null,
        losses: { encrypted_thinking_stripped: 0, role_flattened: 0, aborted_partial_tool: 0, truncated_tool_output: 0, fallback_constructed_context: 0 },
      },
    },
    { source_run_id: TURN.run_id, source_turn_id: TURN.turn_id },
  );

describe("sequencing", () => {
  it("applies only the next seq and drops duplicates", () => {
    const { host, channel } = live();
    channel.receiveFrame(message(4));
    channel.receiveFrame(message(4));
    channel.receiveFrame(message(2));
    expect(channel.roomSeq).toBe(4);
    expect(seqs(channel)).toEqual([1, 2, 3, 4]);
    expect(host.snapshotPulls).toBe(0);
  });

  it("answers a gap by clearing the view and pulling exactly one snapshot", () => {
    const { host, channel } = live();
    channel.receiveTokenDelta(chunk(1));
    channel.receiveFrame(message(6));
    channel.receiveFrame(message(7));
    channel.receiveFrame(message(4));
    channel.receiveUndecodableFrame();
    expect(host.snapshotPulls).toBe(1);
    expect(channel.entries).toEqual([]);
    expect(channel.streamingBuffers.size).toBe(0);
    expect(channel.roomSeq).toBe(3);

    channel.applyJoinReply(snapshot({ roomSeq: 7 }));
    expect(channel.phase).toBe("live");
    expect(seqs(channel)).toEqual(range(1, 7));
  });

  it("pulls one snapshot for an undecodable frame", () => {
    const { host, channel } = live();
    channel.receiveUndecodableFrame();
    expect(host.snapshotPulls).toBe(1);
    expect(channel.entries).toEqual([]);
  });
});

describe("joining", () => {
  it("replays everything that arrived during the join after the reply", () => {
    const { channel } = live();
    reconnect(channel);
    channel.receiveFrame(message(4));
    channel.receiveTurnStarted(started({ room_seq: 4, state_version: 3 }));
    expect(channel.receiveTokenDelta(chunk(1))).toBe("buffered");
    channel.receiveTurnEnded(TURN);
    channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 4, stateVersion: 2, activeTurns: [TURN, OTHER] }));
    expect(channel.roomSeq).toBe(3);

    channel.applyJoinReply(delta({ roomSeq: 3, stateVersion: 1, activeTurns: [TURN] }));
    expect(channel.roomSeq).toBe(4);
    expect(channel.stateVersion).toBe(2);
    expect([...channel.activeTurns]).toEqual([turnKey(OTHER.run_id, OTHER.turn_id)]);
    expect(channel.finalizedTurns.has(KEY)).toBe(true);
  });

  it.each([
    [
      "a replayed frame has a gap",
      (channel: WorkroomChannel) => {
        channel.receiveFrame(message(5));
        channel.receiveFrame(message(6));
      },
    ],
    [
      "a frame could not be decoded",
      (channel: WorkroomChannel) => {
        channel.receiveUndecodableFrame();
        channel.receiveUndecodableFrame();
      },
    ],
    [
      "the join buffer overflowed",
      (channel: WorkroomChannel) => {
        for (let i = 0; i <= 1024; i += 1) channel.receiveTurnEnded(OTHER);
      },
    ],
  ])("requests one replacement, only after the reply, when %s", (_name, arrive) => {
    const { host, channel } = live();
    reconnect(channel);
    arrive(channel);
    expect(host.snapshotPulls).toBe(0);
    channel.applyJoinReply(delta({ roomSeq: 3, activeTurns: [TURN] }));
    expect(host.snapshotPulls).toBe(1);
    expect(channel.entries).toEqual([]);
  });

  it("rejoins from zero when the transport drops with a replacement outstanding", () => {
    const { host, channel } = live();
    channel.receiveFrame(message(9));
    channel.connectionLost();
    channel.receiveFrame(message(4));
    expect(channel.phase).toBe("idle");
    expect(channel.roomSeq).toBe(3);

    channel.connect();
    expect(host.joins.at(-1)).toEqual({ afterSeq: 0, redactionVersion: 0 });
    channel.applyJoinReply(snapshot({ roomSeq: 9 }));
    expect(seqs(channel)).toEqual(range(1, 9));
    expect(host.snapshotPulls).toBe(1);
  });
});

const contiguousDelta = () => delta({ roomSeq: 5, stateVersion: 6, events: messages(4, 5) });

describe("warm reconnect", () => {
  it("joins from the watermarks and applies a contiguous delta with its projection", () => {
    const { host, channel } = live();
    reconnect(channel);
    expect(host.joins.at(-1)).toEqual({ afterSeq: 3, redactionVersion: 0 });
    const plan = [{ item_key: "a", title: "A", state: "done" as const, ordinal: 0 }];
    channel.applyJoinReply(delta({ roomSeq: 5, stateVersion: 4, plan, events: [message(5), message(3), message(4)] }));
    expect(seqs(channel)).toEqual(range(1, 5));
    expect(channel.plan).toEqual(plan);
    expect(channel.stateVersion).toBe(4);
    expect(host.snapshotPulls).toBe(0);
  });

  it.each<[string, () => JoinDelta]>([
    ["is behind the room watermark", () => delta({ roomSeq: 2, stateVersion: 6 })],
    ["carries an older state version", () => delta({ roomSeq: 3, stateVersion: 4 })],
    ["was read at another redaction version", () => ({ ...contiguousDelta(), redaction_version: 1 })],
    ["misses an event", () => delta({ roomSeq: 5, stateVersion: 6, events: [message(5)] })],
    ["disagrees with its own projection", () => ({ ...contiguousDelta(), state_version: 7 })],
  ])("replaces from a snapshot when the delta %s", (_name, bad) => {
    const { host, channel } = live({ stateVersion: 5 });
    reconnect(channel);
    channel.applyJoinReply(bad());
    expect(host.snapshotPulls).toBe(1);
    expect(channel.entries).toEqual([]);
  });
});

describe("redaction", () => {
  it("tombstones the target of the next redaction version in place", () => {
    const { host, channel } = live({ events: [message(1), message(2, "leaked secret"), message(3)] });
    channel.receiveFrame(redaction(4, 2, 1));
    expect(channel.redactionVersion).toBe(1);
    expect(channel.entries.map((entry) => entry.type)).toEqual(["event", "tombstone", "event", "event"]);
    expect(JSON.stringify(channel.entries)).not.toContain("leaked secret");
    expect(host.snapshotPulls).toBe(0);
  });

  it.each<[string, (channel: WorkroomChannel) => void]>([
    ["a redaction frame that skips a version", (channel) => channel.receiveFrame(redaction(4, 2, 2))],
    ["a state update", (channel) => channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 2, redactionVersion: 1 }))],
    ["a turn_started announcement", (channel) => channel.receiveTurnStarted(started({ redaction_version: 1 }))],
    ["an HTTP receipt", (channel) => channel.noteRedactionVersion(1)],
  ])("clears the room and pulls one snapshot on a newer version from %s", (_carrier, deliver) => {
    const { host, channel } = live();
    channel.receiveTokenDelta(chunk(1));
    deliver(channel);
    deliver(channel);
    expect(channel.entries).toEqual([]);
    expect(channel.streamingBuffers.size).toBe(0);
    expect(host.snapshotPulls).toBe(1);
  });

  it("clears at once for an HTTP receipt during a join and replaces after the reply", () => {
    const { host, channel } = live();
    reconnect(channel);
    channel.noteRedactionVersion(1);
    expect(channel.entries).toEqual([]);
    expect(host.snapshotPulls).toBe(0);
    channel.applyJoinReply(snapshot({ roomSeq: 3 }));
    expect(channel.entries).toEqual([]);
    expect(host.snapshotPulls).toBe(1);
  });

  it("ignores state and announcements from an older redaction version", () => {
    const { host, channel } = live({ redactionVersion: 2 });
    channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 9, redactionVersion: 1 }));
    channel.receiveTurnStarted(started({ state_version: 9, redaction_version: 1 }));
    channel.noteRedactionVersion(1);
    expect(channel.stateVersion).toBe(1);
    expect(channel.activeTurns.size).toBe(1);
    expect(host.snapshotPulls).toBe(0);
  });
});

const latestSwitch = (n: number, state: LatestSwitchProjection["state"]): LatestSwitchProjection => ({
  switch_id: uuid(n),
  state,
  fidelity: null,
});
const projectionOf = (marker: number): RoomOptions => ({
  driver: { user_id: uuid(marker), revision: marker, execution_mode: "interactive", mode_generation: marker },
  plan: [{ item_key: "a", title: `plan ${String(marker)}`, state: "pending", ordinal: 0 }],
  diff: { head: "a".repeat(40), dirty: true, changed_paths: marker },
  worktree_claim: {
    instance_id: uuid(1),
    worktree_id: uuid(2),
    owner_run_id: RUN_ID,
    active_switch_id: null,
    fenced_until_stop_of_run_id: null,
    lock_version: marker,
  },
  active_runs: [{ run_id: RUN_ID, access_mode: "writer", state: `state ${String(marker)}` }],
  pending_approvals: [{ approval_id: uuid(marker), run_id: RUN_ID, turn_id: "t1", status: "pending", payload: {} }],
  latest_switch: latestSwitch(marker, "pending"),
});
const projected = (channel: WorkroomChannel) => ({
  driver: channel.driver,
  plan: channel.plan,
  diff: channel.diff,
  claim: channel.worktreeClaim,
  runs: channel.activeRuns,
  approvals: channel.pendingApprovals,
  latestSwitch: channel.latestSwitch,
  active: [...channel.activeTurns],
});

describe("projection", () => {
  it("applies the projection only from a strictly newer state_version", () => {
    const { channel } = live({ stateVersion: 5, ...projectionOf(5) });
    const before = projected(channel);
    const update = (stateVersion: number): RoomStateUpdated => stateUpdate({ roomSeq: 3, stateVersion, activeTurns: [OTHER], ...projectionOf(6) });
    channel.receiveRoomStateUpdated(update(5));
    channel.receiveRoomStateUpdated(update(4));
    expect(projected(channel)).toEqual(before);

    channel.receiveRoomStateUpdated(update(6));
    const applied = update(6);
    expect(projected(channel)).toEqual({
      driver: applied.driver,
      plan: applied.plan,
      diff: applied.diff,
      claim: applied.worktree_claim,
      runs: applied.active_runs,
      approvals: applied.pending_approvals,
      latestSwitch: applied.latest_switch,
      active: [turnKey(OTHER.run_id, OTHER.turn_id)],
    });
  });

  it("never changes the projection from a room event, which only joins the timeline", () => {
    const { channel } = live(projectionOf(5));
    const before = projected(channel);
    const events: RoomEvent[] = [
      roomEvent(4, "plan_updated", { items: [{ item_key: "b", title: "B", state: "done", ordinal: 0 }], updated_item_key: "b", state: "done" }),
      roomEvent(5, "approval_state", { approval_request_id: uuid(77), status: "pending", run_id: RUN_ID, turn_id: TURN.turn_id }),
      roomEvent(6, "driver_changed", { previous_driver_user_id: null, driver_user_id: uuid(78), driver_revision: 9, mode_generation: 9, reason: "takeover" }),
      switchReceipt(7),
    ];
    for (const event of events) channel.receiveFrame(event);
    expect(seqs(channel)).toEqual(range(1, 7));
    expect(projected(channel)).toEqual({ ...before, active: [] });
    expect(channel.latestSwitchReceipt).toBeNull();
  });

  it("tracks only the newest latest_switch and drops the receipt of an aborted one", () => {
    const { channel } = live({ latest_switch: latestSwitch(1, "completed") });
    expect([...channel.switchProgress.keys()]).toEqual([uuid(1)]);
    expect(channel.latestSwitchReceipt?.switchId).toBe(uuid(1));
    channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 2, latest_switch: latestSwitch(2, "aborted") }));
    expect([...channel.switchProgress.keys()]).toEqual([uuid(2)]);
    expect(channel.latestSwitchReceipt).toBeNull();
  });
});

describe("stream previews", () => {
  it("appends only the next chunk of an active turn and freezes at a gap", () => {
    const { channel } = live();
    const outcomes = [1, 1, 2, 4, 3].map((n) => channel.receiveTokenDelta(chunk(n)));
    expect(outcomes).toEqual(["applied", "duplicate", "applied", "gap", "gap"]);
    expect(channel.streamingBuffers.get(KEY)).toMatchObject({ text: "c1c2", incomplete: true });
    expect(channel.receiveTokenDelta(chunk(1, "x", OTHER))).toBe("inactive");
  });

  it.each<[string, (channel: WorkroomChannel) => void]>([
    ["run:turn_ended", (channel) => channel.receiveTurnEnded(TURN)],
    ["its final message", (channel) => channel.receiveFrame(fromTurn(4))],
    [
      "its held draft",
      (channel) =>
        channel.receiveFrame(
          roomEvent(4, "held_draft", { body: "draft", observed_room_seq: 3, room_seq: 4, turn_id: TURN.turn_id }, { source_run_id: TURN.run_id, source_turn_id: TURN.turn_id }),
        ),
    ],
    ["its switch receipt", (channel) => channel.receiveFrame(switchReceipt(4))],
  ])("drops the preview on %s and never reactivates the turn", (_name, finish) => {
    const { channel } = live();
    channel.receiveTokenDelta(chunk(1));
    finish(channel);
    expect(channel.streamingBuffers.size).toBe(0);
    channel.receiveTurnStarted(started({ ...TURN, room_seq: 9, state_version: 9 }));
    channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 4, stateVersion: 10, activeTurns: [TURN] }));
    expect(channel.activeTurns.size).toBe(0);
    expect(channel.receiveTokenDelta(chunk(2))).toBe("finalized");
  });

  it("forgets the oldest finalized turns beyond the cap", () => {
    const { channel } = live();
    for (let i = 0; i <= FINALIZED_TURNS_CAP; i += 1) channel.receiveTurnEnded({ run_id: RUN_ID, turn_id: `f${String(i)}` });
    expect(channel.finalizedTurns.has(turnKey(RUN_ID, "f0"))).toBe(false);
    expect(channel.finalizedTurns.has(turnKey(RUN_ID, "f1"))).toBe(true);
  });

  it.each<[string, (channel: WorkroomChannel) => void]>([
    [
      "a join snapshot",
      (channel) => {
        reconnect(channel);
        channel.applyJoinReply(snapshot({ roomSeq: 3, stateVersion: 3 }));
      },
    ],
    [
      "a join delta",
      (channel) => {
        reconnect(channel);
        channel.applyJoinReply(delta({ roomSeq: 3, stateVersion: 3 }));
      },
    ],
    ["a state update", (channel) => channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 3 }))],
  ])("drops previews of turns that %s no longer lists", (_name, reconcile) => {
    const { channel } = live();
    channel.receiveTokenDelta(chunk(1));
    reconcile(channel);
    expect(channel.streamingBuffers.size).toBe(0);
    expect(channel.activeTurns.size).toBe(0);
  });

  it.each([
    ["a newer state_version at the current room_seq", {}, true],
    ["a state_version that is not newer", { state_version: 1 }, false],
    ["an older room_seq", { room_seq: 2 }, false],
  ])("activates an announced turn: %s", (_name, overrides, active) => {
    const { channel } = live();
    channel.receiveTurnStarted(started(overrides));
    expect(channel.activeTurns.has(turnKey(OTHER.run_id, OTHER.turn_id))).toBe(active);
  });

  it("keeps an announced turn across a room state older than the announcement", () => {
    const { channel } = live();
    channel.receiveTurnStarted(started({ state_version: 5 }));
    channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 4 }));
    expect([...channel.activeTurns]).toEqual([turnKey(OTHER.run_id, OTHER.turn_id)]);
    channel.receiveRoomStateUpdated(stateUpdate({ roomSeq: 3, stateVersion: 6 }));
    expect(channel.activeTurns.size).toBe(0);
  });

  it("coalesces chunks while hidden and writes them once on becoming visible", () => {
    const { host, channel } = live();
    channel.receiveTokenDelta(chunk(1));
    channel.takeDirtyStreams();
    channel.setHidden(true);
    expect([2, 2, 3].map((n) => channel.receiveTokenDelta(chunk(n)))).toEqual(["coalesced", "duplicate", "coalesced"]);
    expect(text(channel)).toBe("c1");
    expect(channel.takeDirtyStreams()).toEqual([]);
    channel.setHidden(false);
    expect(text(channel)).toBe("c1c2c3");
    expect(channel.takeDirtyStreams()).toEqual([KEY]);
    expect(channel.hiddenBufferedBytes()).toBe(0);
    expect(host.snapshotPulls).toBe(0);
  });

  it("refuses chunks after a hidden overflow and replaces from a snapshot on becoming visible", () => {
    const { host, channel } = live();
    channel.setHidden(true);
    expect(channel.receiveTokenDelta(chunk(1, "x".repeat(HIDDEN_BUFFER_CAP_BYTES + 1)))).toBe("overflow");
    expect(channel.receiveTokenDelta(chunk(1))).toBe("overflow");
    expect(channel.hiddenBufferedBytes()).toBe(0);
    expect(host.snapshotPulls).toBe(0);
    channel.setHidden(false);
    expect(host.snapshotPulls).toBe(1);
    expect(channel.entries).toEqual([]);
  });
});

const eventsPage = (events: readonly SequencedFrame[], redactionVersion = 0) => ({ events: [...events], redaction_version: redactionVersion });

/** A room at seq 8 whose window holds `held`. */
const paged = (method: "prependHistory" | "appendHistory" | "replaceWindow") => {
  const room = live({ roomSeq: 8, redactionVersion: 1, events: messages(5, 8) });
  if (method === "appendHistory") room.channel.replaceWindow(eventsPage(messages(2, 4), 1));
  return room;
};

describe("history paging", () => {
  it.each([
    ["prependHistory", messages(3, 4), messages(2, 3), range(3, 8), false],
    ["appendHistory", messages(5, 6), messages(6, 7), range(2, 6), true],
    ["replaceWindow", messages(2, 6), [message(2), message(4)], range(2, 6), true],
  ] as const)("%s applies only a contiguous slice", (method, fits, broken, window, hasNewer) => {
    const { host, channel } = paged(method);
    const before = seqs(channel);
    expect(channel[method](eventsPage(broken, 1))).toBe(false);
    expect(seqs(channel)).toEqual(before);

    expect(channel[method](eventsPage(fits, 1))).toBe(true);
    expect(seqs(channel)).toEqual(window);
    expect(channel.hasNewer).toBe(hasNewer);
    expect(host.snapshotPulls).toBe(0);
  });

  it("returns to the live tail once appended history reaches the watermark", () => {
    const { channel } = paged("appendHistory");
    expect(channel.appendHistory(eventsPage(messages(5, 8), 1))).toBe(true);
    expect(channel.hasNewer).toBe(false);
  });
});

const append = (channel: WorkroomChannel, from: number, to: number, body?: string): void => {
  for (const frame of messages(from, to)) channel.receiveFrame(body === undefined ? frame : { ...frame, payload: { body } });
};
const big = "x".repeat(65_536);

describe("window bounds", () => {
  it("keeps the newest events within the entry cap", () => {
    const { channel } = live({ roomSeq: 0 });
    append(channel, 1, WINDOW_MAX_EVENTS + 5);
    expect(seqs(channel)).toEqual(range(6, WINDOW_MAX_EVENTS + 5));
  });

  it("keeps the newest events within the byte cap", () => {
    const { channel } = live({ roomSeq: 0 });
    const count = Math.ceil(WINDOW_MAX_BYTES / big.length) + 2;
    append(channel, 1, count, big);
    expect(channel.windowBytes).toBeLessThanOrEqual(WINDOW_MAX_BYTES);
    expect(channel.entries.length).toBeGreaterThan(100);
    expect(channel.entries.at(-1)?.seq).toBe(count);
    expect(channel.entries[0]?.seq).toBeGreaterThan(1);
  });

  it.each([
    ["entry", WINDOW_MAX_EVENTS, undefined],
    ["byte", 127, big],
  ])("keeps the reader's place at the %s cap while not following the tail", (_cap, held, body) => {
    const { channel } = live({ roomSeq: 0 });
    append(channel, 1, held, body);
    channel.setFollowTail(false);
    append(channel, held + 1, held + 2, body);
    expect(channel.entries[0]?.seq).toBe(1);
    expect(channel.entries.at(-1)?.seq).toBe(held);
    expect(channel.roomSeq).toBe(held + 2);
    expect(channel.hasNewer).toBe(true);
  });

  it("evicts the newest events when older history fills the window", () => {
    const { channel } = live({ roomSeq: 700, events: messages(601, 700) });
    for (let from = 501; from >= 101; from -= 100) channel.prependHistory({ events: messages(from, from + 99), redaction_version: 0 });
    expect(seqs(channel)).toEqual(range(101, 700));
    expect(channel.prependHistory({ events: messages(1, 100), redaction_version: 0 })).toBe(true);
    expect(seqs(channel)).toEqual(range(1, WINDOW_MAX_EVENTS));
    expect(channel.hasNewer).toBe(true);
  });

  it("does not append live events behind a paged-away window", () => {
    const { channel } = live({ roomSeq: 8, events: messages(5, 8) });
    channel.replaceWindow({ events: messages(2, 4), redaction_version: 0 });
    channel.receiveFrame(message(9));
    expect(seqs(channel)).toEqual(range(2, 4));
    expect(channel.hasNewer).toBe(true);
  });
});
