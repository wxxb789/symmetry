// A WorkroomSource backed by the deterministic fixture instead of Phoenix: the same
// reducer, projection and page code, with joins, history pages and command receipts
// answered locally. Used by the perf harness, stories and browser tests.
import { createSignal } from "solid-js";
import { WorkroomChannel, type ChannelHost } from "../lib/workroom-channel.ts";
import { createWorkroomView } from "../lib/workroom-store.ts";
import { uuidv7 } from "../lib/uuidv7.ts";
import type { JoinSnapshot } from "../lib/wire-schemas.ts";
import { FIXTURE_WORKROOM, fixtureFrames, fixtureSnapshot } from "./fixture-data.ts";
import type { WorkroomSource } from "./source.ts";

export interface FixtureSourceOptions {
  readonly cutSeq: number;
  readonly windowSize?: number;
  readonly activeTurns?: JoinSnapshot["active_turns"];
  readonly scheduleFrame?: (cb: () => void) => void;
}

export function createFixtureSource(options: FixtureSourceOptions): WorkroomSource {
  const [state, setState] = createSignal<"connecting" | "live" | "offline">("connecting");
  // Frames delivered live (advanceFixtureCut) extend the room beyond the initial cut.
  const cut = (): number => Math.max(options.cutSeq, channel.contiguousSeq);
  const host: ChannelHost = {
    join: () => {
      queueMicrotask(() => {
        channel.applyJoinReply(fixtureSnapshot(cut(), options.windowSize ?? 600, 1, options.activeTurns ?? []));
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
      channel.beginCommand(kind, clientMsgId, typeof payload["body"] === "string" ? payload["body"] : null);
      view.sync();
      return clientMsgId;
    },
    history: (fromSeq, toSeq) => Promise.resolve(fixtureFrames(fromSeq, Math.min(toSeq, cut()))),
  };
}

export function advanceFixtureCut(source: WorkroomSource, toSeq: number): void {
  const from = source.channel.contiguousSeq + 1;
  for (const frame of fixtureFrames(from, toSeq)) source.channel.receiveFrame(frame);
  source.view.sync();
}
