import { createSignal } from "solid-js";
import { WorkroomChannel, type ChannelHost } from "../lib/workroom-channel.ts";
import { createWorkroomView, type FrameScheduler } from "../lib/workroom-store.ts";
import { uuidv7 } from "../lib/uuidv7.ts";
import type { DriverState, JoinReply, JoinSnapshot } from "../lib/wire-schemas.ts";
import { FIXTURE_WORKROOM, fixtureFrames, fixtureSnapshot } from "./fixture-data.ts";
import type { WorkroomSource } from "./source.ts";

export interface FixtureSourceOptions {
  readonly cutSeq: number;
  readonly windowSize?: number;
  readonly activeTurns?: JoinSnapshot["active_turns"];
  readonly driver?: DriverState;
  readonly scheduleFrame?: FrameScheduler;
}

export function createFixtureSource(options: FixtureSourceOptions): WorkroomSource {
  const [state, setState] = createSignal<"connecting" | "live" | "offline">("connecting");
  const cut = (): number => Math.max(options.cutSeq, channel.contiguousSeq);
  /** Like Control: a warm rejoin within 500 events replays a delta; a cold join gets a snapshot. */
  const joinReply = (afterSeq: number, redactionVersion: number): JoinReply => {
    const activeTurns = options.activeTurns ?? [];
    if (afterSeq > 0 && cut() - afterSeq <= 500) {
      return { mode: "delta", cut_seq: cut(), redaction_version: redactionVersion, active_turns: activeTurns, events: fixtureFrames(afterSeq + 1, cut()) };
    }
    const snapshot = fixtureSnapshot(cut(), options.windowSize ?? 600, 1, activeTurns);
    return options.driver === undefined ? snapshot : { ...snapshot, driver: options.driver };
  };
  const host: ChannelHost = {
    join: (afterSeq, redactionVersion) => {
      queueMicrotask(() => {
        channel.applyJoinReply(joinReply(afterSeq, redactionVersion));
        view.sync();
        setState("live");
      });
    },
    armGapTimer: () => undefined,
    cancelGapTimer: () => undefined,
    fetchGap: (afterSeq, toSeq) => {
      queueMicrotask(() => {
        channel.applyCatchUp(fixtureFrames(afterSeq + 1, toSeq));
        view.sync();
      });
    },
    // The fixture has no durable switch store; its frames are the whole room.
    fetchSwitch: () => undefined,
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
    history: (fromSeq, toSeq) => Promise.resolve({ events: fixtureFrames(fromSeq, Math.min(toSeq, cut())), redaction_version: channel.redactionVersion }),
  };
}

export function advanceFixtureCut(source: WorkroomSource, toSeq: number): void {
  const from = source.channel.contiguousSeq + 1;
  for (const frame of fixtureFrames(from, toSeq)) source.channel.receiveFrame(frame);
  source.view.sync();
}
