import { createLiveWorkroom, type LiveWorkroom, type RoomInbox, type RoomTransport } from "../lib/live-workroom.ts";
import type { FrameScheduler } from "../lib/workroom-store.ts";
import type { DriverState, JoinReply, JoinSnapshot } from "../lib/contract.ts";
import { FIXTURE_WORKROOM, fixtureFrames, fixtureSnapshot } from "./fixture-data.ts";

export interface FixtureRoomOptions {
  readonly cutSeq: number;
  readonly windowSize?: number;
  readonly activeTurns?: JoinSnapshot["active_turns"];
  readonly driver?: DriverState;
  readonly scheduleFrame?: FrameScheduler;
  /** Wraps the fixture adapter, e.g. to hold history reads or record sends. */
  readonly transport?: (base: RoomTransport) => RoomTransport;
}

export interface FixtureRoom extends LiveWorkroom {
  /** Stands in for Control's pushes. */
  readonly server: RoomInbox;
}

const FIXTURE_TASK = "0193ad10-0000-7000-8000-0000000000e1";

/** A live room over the fixture adapter of the transport: deterministic data, and commands stay pending. */
export function createFixtureRoom(options: FixtureRoomOptions): FixtureRoom {
  let server!: RoomInbox;
  const cut = (): number => Math.max(options.cutSeq, room.diagnostics().roomSeq);
  const activeTurns = (): JoinSnapshot["active_turns"] => options.activeTurns ?? [];
  const snapshot = (): JoinSnapshot => {
    const base = fixtureSnapshot(cut(), options.windowSize ?? 100, 1, activeTurns());
    const adjusted = { ...base, redaction_version: room.diagnostics().redactionVersion };
    return options.driver === undefined ? adjusted : { ...adjusted, driver: options.driver };
  };
  /** Like Control: a warm rejoin within 100 events replays a delta; a cold join gets a snapshot. */
  const joinReply = (afterSeq: number, redactionVersion: number): JoinReply => {
    const snap = snapshot();
    if (afterSeq === 0 || cut() - afterSeq > 100) return snap;
    return {
      mode: "delta",
      room_seq: snap.room_seq,
      state_version: snap.state_version,
      redaction_version: redactionVersion,
      active_turns: [...activeTurns()],
      events: fixtureFrames(afterSeq + 1, snap.room_seq),
      projection: snap,
    };
  };
  const reply = (build: () => JoinReply): void => {
    queueMicrotask(() => {
      if (room.diagnostics().phase === "joining") server.joined(build());
    });
  };
  const adapter = (inbox: RoomInbox): RoomTransport => {
    server = inbox;
    const base: RoomTransport = {
      open: () => inbox.rejoin(),
      join: (afterSeq, redactionVersion) => reply(() => joinReply(afterSeq, redactionVersion)),
      pullSnapshot: () => reply(snapshot),
      history: (fromSeq, toSeq) =>
        Promise.resolve({
          events: fixtureFrames(Math.max(1, fromSeq), Math.min(toSeq, cut())),
          redaction_version: room.diagnostics().redactionVersion,
        }),
      // A fixture room has no Control to answer commands.
      post: () => new Promise(() => undefined),
      push: () => undefined,
      close: () => undefined,
    };
    return options.transport?.(base) ?? base;
  };
  const room = createLiveWorkroom({
    workroomId: FIXTURE_WORKROOM,
    taskId: () => FIXTURE_TASK,
    scheduleFrame: options.scheduleFrame,
    transport: adapter,
  });
  return { ...room, server };
}

export function advanceFixtureCut(room: FixtureRoom, toSeq: number): void {
  for (const frame of fixtureFrames(room.diagnostics().roomSeq + 1, toSeq)) room.server.frame(frame);
}
