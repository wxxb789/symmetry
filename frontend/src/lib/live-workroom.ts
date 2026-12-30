import { createSignal, type Accessor } from "solid-js";
import { createRoomCommands, type CommandTransport, type RoomCommands } from "./room-commands.ts";
import type {
  EventsPage,
  JoinReply,
  RoomStateUpdated,
  SequencedFrame,
  TokenDelta,
  TurnEnded,
  TurnStarted,
} from "./contract.ts";
import { WorkroomChannel, type ChannelHost } from "./workroom-channel.ts";
import { createWorkroomView, type FrameScheduler, type WorkroomView } from "./workroom-store.ts";

const PAGE_SIZE = 100;
/** A tail jump that keeps racing new live events gives up after this many reads. */
const PAGE_ATTEMPTS = 3;

export type ConnectionState = "connecting" | "live" | "offline";

/** Which part of history the timeline window moves to: a neighbouring page, the live tail, or around one seq. */
export type HistoryDirection = "older" | "newer" | "tail" | { readonly around: number };

/** What a transport reports into its room. Each report is projected into the view before it returns. */
export interface RoomInbox {
  /** A join attempt (or the wait for the socket) started. */
  readonly connecting: () => void;
  /** The transport is ready: (re)join from the room's watermark through `RoomTransport.join`. */
  readonly rejoin: () => void;
  /** Applies a join or snapshot reply; true when the room is live afterwards. */
  readonly joined: (reply: JoinReply) => boolean;
  /** The transport dropped; frames are refused until the next `rejoin`. */
  readonly lost: () => void;
  readonly frame: (frame: SequencedFrame) => void;
  readonly turnStarted: (ref: TurnStarted) => void;
  readonly tokenDelta: (delta: TokenDelta) => void;
  readonly turnEnded: (ref: TurnEnded) => void;
  readonly stateUpdated: (update: RoomStateUpdated) => void;
  /** A frame failed validation; its content is never guessed. */
  readonly undecodable: () => void;
}

/**
 * How one room reaches Control. Two adapters: Phoenix plus HTTP (`workroom-socket.ts`) and the
 * in-memory fixture. An adapter owns joins, reconnection and request cancellation, never room state.
 */
export interface RoomTransport extends ChannelHost, CommandTransport {
  /** Starts connecting; called once, after the room can receive reports. */
  readonly open: () => void;
  /** The page of frames with seq in [fromSeq, toSeq] and the redaction version it was read at; null when unavailable. */
  readonly history: (fromSeq: number, toSeq: number, signal: AbortSignal) => Promise<EventsPage | null>;
  readonly close: () => void;
}

/** Reducer counters for the perf harness and tests; read on demand, never reactive. */
export interface RoomDiagnostics {
  readonly phase: WorkroomChannel["phase"];
  readonly roomSeq: number;
  readonly redactionVersion: number;
  readonly windowBytes: number;
  readonly followTail: boolean;
  /** UTF-16 length of the live stream previews, flushed or not. */
  readonly streamBufferChars: number;
  readonly hidden: boolean;
  readonly needsSnapshotOnVisible: boolean;
  readonly hiddenBytes: number;
  readonly hiddenChunks: number;
}

/** One live Workroom: a read-only view of the room and the operator's intents. */
export interface LiveWorkroom {
  readonly workroomId: string;
  readonly view: WorkroomView;
  readonly state: Accessor<ConnectionState>;
  readonly commands: RoomCommands;
  /**
   * Moves the timeline window. False when nothing was applied: there is no such page, the read failed or
   * was aborted, or the page no longer fits the room (a newer redaction replaces the room by snapshot).
   */
  readonly page: (direction: HistoryDirection, signal?: AbortSignal) => Promise<boolean>;
  /** Whether new events keep the window pinned to the live tail (the reader is at the end). */
  readonly followTail: (follow: boolean) => void;
  readonly diagnostics: () => RoomDiagnostics;
  readonly dispose: () => void;
}

export interface LiveWorkroomOptions {
  readonly workroomId: string;
  readonly transport: (inbox: RoomInbox) => RoomTransport;
  /** The bound task for the driver and switch commands, once known. */
  readonly taskId?: (() => string | null) | undefined;
  readonly scheduleFrame?: FrameScheduler | undefined;
}

/** Composes the reducer, its view projection, history paging and room commands over one transport. */
export function createLiveWorkroom(options: LiveWorkroomOptions): LiveWorkroom {
  const { workroomId } = options;
  // Written while the owning component is still being set up: the first join starts inside this call.
  const [state, setState] = createSignal<ConnectionState>("connecting", { ownedWrite: true });
  const closed = new AbortController();
  const channel: WorkroomChannel = new WorkroomChannel({
    join: (afterSeq, redactionVersion) => transport.join(afterSeq, redactionVersion),
    pullSnapshot: () => transport.pullSnapshot(),
  });
  const { view, sync } = createWorkroomView(channel, { scheduleFrame: options.scheduleFrame });

  const applied = <A extends readonly unknown[]>(input: (...args: A) => unknown): ((...args: A) => void) => {
    return (...args) => {
      input(...args);
      sync();
    };
  };
  const inbox: RoomInbox = {
    connecting: () => setState("connecting"),
    rejoin: () => channel.connect(),
    joined: (reply) => {
      channel.applyJoinReply(reply);
      sync();
      const live = channel.phase === "live";
      if (live) setState("live");
      return live;
    },
    lost: () => {
      channel.connectionLost();
      sync();
      setState("offline");
    },
    frame: applied((frame: SequencedFrame) => channel.receiveFrame(frame)),
    turnStarted: applied((ref: TurnStarted) => channel.receiveTurnStarted(ref)),
    tokenDelta: applied((delta: TokenDelta) => channel.receiveTokenDelta(delta)),
    turnEnded: applied((ref: TurnEnded) => channel.receiveTurnEnded(ref)),
    stateUpdated: applied((update: RoomStateUpdated) => channel.receiveRoomStateUpdated(update)),
    undecodable: applied(() => channel.receiveUndecodableFrame()),
  };
  const transport = options.transport(inbox);
  const commands = createRoomCommands({
    workroomId,
    taskId: options.taskId ?? (() => null),
    channel,
    view,
    sync,
    transport,
  });

  const range = (direction: HistoryDirection): readonly [number, number] => {
    const first = channel.entries[0]?.seq ?? 1;
    const last = channel.entries.at(-1)?.seq ?? 0;
    const live = channel.roomSeq;
    if (direction === "older") return [Math.max(1, first - PAGE_SIZE), first - 1];
    if (direction === "newer") return [last + 1, last + PAGE_SIZE];
    if (direction === "tail") return [Math.max(1, live - PAGE_SIZE + 1), live];
    return [Math.max(1, direction.around - PAGE_SIZE), Math.min(live, direction.around + PAGE_SIZE)];
  };

  const page: LiveWorkroom["page"] = async (direction, signal) => {
    const aborted = signal === undefined ? closed.signal : AbortSignal.any([signal, closed.signal]);
    for (let attempt = 0; attempt < PAGE_ATTEMPTS; attempt += 1) {
      const [from, to] = range(direction);
      if (to < from) return false;
      const read = await transport.history(from, to, aborted);
      if (aborted.aborted || read === null) return false;
      const moved =
        direction === "older"
          ? channel.prependHistory(read)
          : direction === "newer"
            ? channel.appendHistory(read)
            : channel.replaceWindow(read);
      sync();
      if (moved && direction === "tail" && channel.hasNewer) continue;
      return moved;
    }
    return false;
  };

  transport.open();

  return {
    workroomId,
    view,
    state,
    commands,
    page,
    followTail: (follow) => channel.setFollowTail(follow),
    diagnostics: () => ({
      phase: channel.phase,
      roomSeq: channel.roomSeq,
      redactionVersion: channel.redactionVersion,
      windowBytes: channel.windowBytes,
      followTail: channel.followTail,
      streamBufferChars: [...channel.streamingBuffers.values()].reduce((sum, buffer) => sum + buffer.text.length, 0),
      hidden: channel.hidden,
      needsSnapshotOnVisible: channel.needsSnapshotOnVisible,
      hiddenBytes: channel.hiddenBufferedBytes(),
      hiddenChunks: channel.hiddenBufferedChunks(),
    }),
    dispose: () => {
      closed.abort();
      transport.close();
    },
  };
}
