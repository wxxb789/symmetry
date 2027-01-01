/**
 * Drives a `LiveWorkroom` over the production fixture adapter with every outbound call recorded and
 * stream flushes run by hand.
 *
 * Solid batches writes: browser tests call `flush()` from `solid-js` before reading `room.view`, and
 * node tests use `createNodeRoom`, whose reads flush.
 */
import { createRoot, flush } from "solid-js";
import { onTestFinished } from "vitest";
import type { ApiResult } from "../lib/api.ts";
import type { EventsPage } from "../lib/contract.ts";
import type { RoomTransport } from "../lib/live-workroom.ts";
import type { PushReply } from "../lib/room-commands.ts";
import type { ChannelHost, CommandKind } from "../lib/workroom-channel.ts";
import type { FrameScheduler } from "../lib/workroom-store.ts";
import { createFixtureRoom, type FixtureRoom, type FixtureRoomOptions } from "../workroom/fixture-room.ts";
import { stubDocument } from "./browser-globals.ts";

export interface SentJoin {
  readonly afterSeq: number;
  readonly redactionVersion: number;
}
export interface SentPush {
  readonly event: CommandKind;
  readonly payload: Readonly<Record<string, unknown>>;
  /** Delivers Control's reply (or a timeout). */
  readonly settle: (reply: PushReply) => void;
}
export interface SentPost {
  readonly url: string;
  readonly body: Readonly<Record<string, unknown>>;
  /** Completes the HTTP call; null means the room is gone and the outcome is ignored. */
  readonly respond: (result: ApiResult<unknown> | null) => void;
  readonly fail: (error: Error) => void;
}
export interface SentHistory {
  readonly fromSeq: number;
  readonly toSeq: number;
  readonly signal: AbortSignal;
  readonly respond: (page: EventsPage | null) => void;
}

export interface Sent {
  readonly joins: SentJoin[];
  readonly snapshotPulls: number;
  readonly pushes: SentPush[];
  readonly posts: SentPost[];
  readonly history: SentHistory[];
  readonly closed: boolean;
}

export interface TestRoomOptions extends Partial<Omit<FixtureRoomOptions, "transport" | "scheduleFrame">> {
  /**
   * `fixture` (default): joins, snapshot pulls and history are answered from the fixture data.
   * `manual`: nothing is answered; reply with `room.server.joined(...)` and `sent.history[i].respond(...)`.
   */
  readonly serve?: "fixture" | "manual";
}

export interface TestRoom {
  readonly room: FixtureRoom;
  readonly sent: Sent;
  /** Runs the scheduled stream flush, if any. */
  readonly frame: () => void;
}

/** A manual `FrameScheduler`: `frame()` runs what was scheduled and not cancelled. */
export function manualFrames(): { readonly scheduleFrame: FrameScheduler; readonly frame: () => void } {
  let pending: (() => void)[] = [];
  return {
    scheduleFrame: (callback) => {
      pending.push(callback);
      return () => {
        pending = pending.filter((other) => other !== callback);
      };
    },
    frame: () => {
      const due = pending;
      pending = [];
      for (const callback of due) callback();
    },
  };
}

/**
 * In `fixture` mode the initial join is answered on a microtask: `await Promise.resolve()` before
 * expecting `room.state()` to be `live`.
 */
export function createTestRoom(options: TestRoomOptions = {}): TestRoom {
  const { serve = "fixture", cutSeq = 0, ...fixture } = options;
  const manual = serve === "manual";
  const frames = manualFrames();
  const sent = {
    joins: [] as SentJoin[],
    snapshotPulls: 0,
    pushes: [] as SentPush[],
    posts: [] as SentPost[],
    history: [] as SentHistory[],
    closed: false,
  };
  const record = (base: RoomTransport): RoomTransport => ({
    ...base,
    join: (afterSeq, redactionVersion) => {
      sent.joins.push({ afterSeq, redactionVersion });
      if (!manual) base.join(afterSeq, redactionVersion);
    },
    pullSnapshot: () => {
      sent.snapshotPulls += 1;
      if (!manual) base.pullSnapshot();
    },
    history: (fromSeq, toSeq, signal) => {
      const answer = Promise.withResolvers<EventsPage | null>();
      sent.history.push({ fromSeq, toSeq, signal, respond: answer.resolve });
      if (!manual) void base.history(fromSeq, toSeq, signal).then(answer.resolve);
      return answer.promise;
    },
    post: (url, _reply, body) => {
      const answer = Promise.withResolvers<ApiResult<never> | null>();
      sent.posts.push({
        url,
        body: body as SentPost["body"],
        respond: (result) => answer.resolve(result as ApiResult<never> | null),
        fail: answer.reject,
      });
      return answer.promise;
    },
    push: (event, payload, settle) => {
      sent.pushes.push({ event, payload: payload as SentPush["payload"], settle });
    },
    close: () => {
      sent.closed = true;
    },
  });
  // The view's visibility listener needs an owner; both it and the room end with the test.
  const room = createRoot((dispose) => {
    const created = createFixtureRoom({ ...fixture, cutSeq, scheduleFrame: frames.scheduleFrame, transport: record });
    onTestFinished(() => {
      created.dispose();
      dispose();
    });
    return created;
  });
  return { room, sent, frame: frames.frame };
}

/** Every property access applies the pending writes first. */
const flushedReads = <T extends object>(target: T): T =>
  new Proxy(target, {
    get: (object, property) => {
      const value: unknown = Reflect.get(object, property);
      if (typeof value !== "function") {
        flush();
        return value;
      }
      return (...args: unknown[]): unknown => {
        flush();
        return Reflect.apply(value, object, args) as unknown;
      };
    },
  });

export interface NodeRoom extends TestRoom {
  readonly page: ReturnType<typeof stubDocument>;
}

/** `createTestRoom` for node tests: over a stubbed `page`, with `view`, `commands` and `state` reads current. */
export function createNodeRoom(options: TestRoomOptions = {}): NodeRoom {
  const page = stubDocument();
  const { room, ...rest } = createTestRoom(options);
  // The view starts listening to the page once its owner settles.
  flush();
  const state = (): ReturnType<FixtureRoom["state"]> => {
    flush();
    return room.state();
  };
  return { ...rest, page, room: { ...room, view: flushedReads(room.view), commands: flushedReads(room.commands), state } };
}

/** For tests of the `WorkroomChannel` reducer itself: records the joins and snapshot pulls it asks for. */
export function recordingHost(): ChannelHost & { readonly joins: SentJoin[]; readonly snapshotPulls: number } {
  const host = {
    joins: [] as SentJoin[],
    snapshotPulls: 0,
    join: (afterSeq: number, redactionVersion: number): void => {
      host.joins.push({ afterSeq, redactionVersion });
    },
    pullSnapshot: (): void => {
      host.snapshotPulls += 1;
    },
  };
  return host;
}
