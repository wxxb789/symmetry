import { createSignal } from "solid-js";
import { WorkroomChannel, type ChannelHost } from "../lib/workroom-channel.ts";
import { createWorkroomView, type FrameScheduler } from "../lib/workroom-store.ts";
import { uuidv7 } from "../lib/uuidv7.ts";
import type { DriverState, EventsPage, JoinDelta, JoinReply, JoinSnapshot, RoomProjection } from "../lib/wire-schemas.ts";
import { FIXTURE_WORKROOM, fixtureFrames, fixtureSnapshot } from "./fixture-data.ts";
import type { WorkroomSource } from "./source.ts";

export interface FixtureSourceOptions {
  readonly cutSeq: number;
  readonly windowSize?: number;
  readonly activeTurns?: JoinSnapshot["active_turns"];
  readonly driver?: DriverState;
  readonly scheduleFrame?: FrameScheduler;
}

function projectionOf(snap: JoinSnapshot): RoomProjection {
  return {
    state_version: snap.state_version,
    driver: snap.driver,
    worktree_claim: snap.worktree_claim,
    active_runs: snap.active_runs,
    gdd_stage: snap.gdd_stage,
    plan: snap.plan,
    diff: snap.diff,
    pending_approvals: snap.pending_approvals,
    latest_switch: snap.latest_switch,
  };
}

export function createFixtureSource(options: FixtureSourceOptions): WorkroomSource {
  const [state, setState] = createSignal<"connecting" | "live" | "offline">("connecting");
  const cut = (): number => Math.max(options.cutSeq, channel.roomSeq);
  const liveNow = (): boolean => channel.phase === "live";
  const activeTurns = (): JoinSnapshot["active_turns"] => options.activeTurns ?? [];
  const snapshot = (): JoinSnapshot => {
    const base = fixtureSnapshot(cut(), options.windowSize ?? 100, 1, activeTurns());
    const adjusted = { ...base, redaction_version: channel.redactionVersion };
    return options.driver === undefined ? adjusted : { ...adjusted, driver: options.driver };
  };
  /** Like Control: a warm rejoin within 100 events replays a delta; a cold join gets a snapshot. */
  const joinReply = (afterSeq: number, redactionVersion: number): JoinReply => {
    if (afterSeq > 0 && cut() - afterSeq <= 100) {
      const snap = snapshot();
      const delta: JoinDelta = {
        mode: "delta",
        room_seq: snap.room_seq,
        state_version: snap.state_version,
        redaction_version: redactionVersion,
        active_turns: [...activeTurns()],
        events: fixtureFrames(afterSeq + 1, snap.room_seq),
        projection: projectionOf(snap),
      };
      return delta;
    }
    return snapshot();
  };
  const host: ChannelHost = {
    join: (afterSeq, redactionVersion) => {
      queueMicrotask(() => {
        if (channel.phase !== "joining") return;
        channel.applyJoinReply(joinReply(afterSeq, redactionVersion));
        view.sync();
        if (liveNow()) setState("live");
      });
    },
    pullSnapshot: () => {
      queueMicrotask(() => {
        if (channel.phase !== "joining") return;
        channel.applyJoinReply(snapshot());
        view.sync();
        if (liveNow()) setState("live");
      });
    },
  };
  const channel = new WorkroomChannel(host);
  const view = createWorkroomView(channel, options.scheduleFrame === undefined ? {} : { scheduleFrame: options.scheduleFrame });
  channel.connect();
  return {
    workroomId: FIXTURE_WORKROOM,
    channel,
    view,
    state,
    send: (kind, payload, clientMsgId = uuidv7()) => {
      channel.beginCommand(kind, clientMsgId, payload);
      view.sync();
      return clientMsgId;
    },
    history: (fromSeq, toSeq): Promise<EventsPage | null> => {
      const page: EventsPage = {
        events: fixtureFrames(Math.max(1, fromSeq), Math.min(toSeq, cut())),
        redaction_version: channel.redactionVersion,
      };
      return Promise.resolve(page);
    },
  };
}

export function advanceFixtureCut(source: WorkroomSource, toSeq: number): void {
  const from = source.channel.roomSeq + 1;
  for (const frame of fixtureFrames(from, toSeq)) source.channel.receiveFrame(frame);
  source.view.sync();
}
