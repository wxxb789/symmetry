import { Socket, type Channel, type SocketConnectOption } from "phoenix";
import * as v from "valibot";
import { requestJson } from "./api.ts";
import { uuidv7 } from "./uuidv7.ts";
import { decodeWireValue, scanWireJson } from "./wire-json.ts";
import {
  CommandReceipt,
  CommandRejection,
  EventsPage,
  JoinReply,
  SequencedFrame,
  TokenDelta,
  TurnEnded,
  TurnStarted,
} from "./wire-schemas.ts";
import { WorkroomChannel, type ChannelHost, type CommandKind } from "./workroom-channel.ts";
import { createWorkroomView, type WorkroomView } from "./workroom-store.ts";

const PhoenixMessage = v.tuple([v.nullable(v.string()), v.nullable(v.string()), v.string(), v.string(), v.unknown()]);
/** Delay before the reducer rejoins after a lost transport or failed join (per consecutive failure). */
export const REJOIN_BACKOFF_MS = [250, 1000, 2500, 5000, 10_000] as const;

/** Text frames only; `scanWireJson` rejects an oversized frame before scanning it. */
function decodeFrame(raw: unknown, callback: (message: unknown) => void): void {
  if (typeof raw !== "string") return;
  const scanned = scanWireJson(raw);
  const decoded = scanned.ok ? decodeWireValue(PhoenixMessage, scanned.data) : null;
  if (decoded?.ok !== true) return;
  const [join_ref, ref, topic, event, payload] = decoded.data;
  callback({ join_ref, ref, topic, event, payload });
}

export function createPortalSocket(options: Partial<SocketConnectOption> = {}): Socket {
  return new Socket("/portal/socket", { ...options, decode: decodeFrame });
}

let shared: Socket | null = null;

function sharedSocket(): Socket {
  if (shared === null) {
    shared = createPortalSocket();
    shared.connect();
  }
  return shared;
}

export type ConnectionState = "connecting" | "live" | "offline";

export interface WorkroomConnection {
  readonly view: WorkroomView;
  readonly channel: WorkroomChannel;
  /** Sends a mutation with a fresh UUIDv7 client_msg_id, or retries `clientMsgId` with its original payload. */
  readonly send: (kind: CommandKind, payload: Record<string, unknown>, clientMsgId?: string) => string;
  readonly onState: (listener: (state: ConnectionState) => void) => void;
  readonly dispose: () => void;
}

/**
 * Binds one `workroom:<id>` reducer to the socket. Every join attempt is a fresh Phoenix channel carrying
 * the reducer's cursor at that moment; Phoenix's own automatic rejoin (which would resend stale params) is
 * cancelled by leaving the failed channel, and the reducer rejoins from `contiguousSeq` instead.
 */
export function connectWorkroom(workroomId: string, options: { readonly socket?: Socket } = {}): WorkroomConnection {
  const socket = options.socket ?? sharedSocket();
  let phoenixChannel: Channel | null = null;
  let attempt = 0;
  let failures = 0;
  let awaitingOpen = false;
  let rejoinTimer: number | undefined;
  let gapTimer: number | undefined;
  let catchUp: AbortController | null = null;
  const listeners = new Set<(state: ConnectionState) => void>();
  const emit = (state: ConnectionState): void => {
    for (const listener of listeners) listener(state);
  };

  const leaveCurrent = (): void => {
    const stale = phoenixChannel;
    phoenixChannel = null;
    stale?.leave();
  };

  /** Abandons the current attempt (fencing its callbacks) and schedules a rejoin from the reducer's cursor. */
  const lost = (): void => {
    attempt += 1;
    leaveCurrent();
    channel.connectionLost();
    view.sync();
    emit("offline");
    const delay = REJOIN_BACKOFF_MS[Math.min(failures, REJOIN_BACKOFF_MS.length - 1)];
    failures += 1;
    window.clearTimeout(rejoinTimer);
    rejoinTimer = window.setTimeout(() => {
      if (socket.isConnected()) channel.connect();
      else awaitingOpen = true;
    }, delay);
  };

  const host: ChannelHost = {
    join: (afterSeq, redactionVersion) => {
      attempt += 1;
      const id = attempt;
      const current = (): boolean => id === attempt;
      window.clearTimeout(rejoinTimer);
      awaitingOpen = false;
      leaveCurrent();
      emit("connecting");
      const joined = socket.channel(`workroom:${workroomId}`, { after_seq: afterSeq, redaction_version: redactionVersion });
      phoenixChannel = joined;
      bindEvents(joined, current);
      joined.onError(() => {
        if (current()) lost();
      });
      // A server-sent `phx_close` removes the channel while the socket stays up; our own leaves bump
      // `attempt` first, so only an unexpected close of the current attempt reconnects.
      joined.onClose(() => {
        if (current()) lost();
      });
      joined
        .join()
        .receive("ok", (reply: unknown) => {
          if (!current()) return;
          const decoded = decodeWireValue(JoinReply, reply);
          if (!decoded.ok) {
            lost();
            return;
          }
          channel.applyJoinReply(decoded.data);
          view.sync();
          // A reply that forced a resnapshot started a newer attempt; only this attempt's success is live.
          if (current() && channel.phase === "live") {
            failures = 0;
            emit("live");
          }
        })
        .receive("error", () => {
          if (current()) lost();
        })
        .receive("timeout", () => {
          if (current()) lost();
        });
    },
    armGapTimer: (ms) => {
      window.clearTimeout(gapTimer);
      gapTimer = window.setTimeout(() => {
        channel.gapTimerFired();
        view.sync();
      }, ms);
    },
    cancelGapTimer: () => window.clearTimeout(gapTimer),
    fetchGap: (afterSeq, toSeq) => {
      catchUp?.abort();
      const controller = new AbortController();
      catchUp = controller;
      const query = new URLSearchParams({ after_seq: String(afterSeq), to_seq: String(toSeq) });
      void requestJson(EventsPage, `/api/v2/workrooms/${encodeURIComponent(workroomId)}/events?${query.toString()}`, { signal: controller.signal }).then((page) => {
        if (controller.signal.aborted) return;
        if (page.ok) channel.applyCatchUp(page.data.events);
        else channel.catchUpFailed();
        view.sync();
      });
    },
  };

  const channel = new WorkroomChannel(host);
  const view = createWorkroomView(channel);
  const openRef = socket.onOpen(() => {
    if (!awaitingOpen) return;
    awaitingOpen = false;
    channel.connect();
  });

  function bindEvents(target: Channel, current: () => boolean): void {
    const on = <S extends v.GenericSchema>(event: string, schema: S, apply: (data: v.InferOutput<S>) => void): void => {
      target.on(event, (payload: unknown) => {
        if (!current()) return;
        const decoded = decodeWireValue(schema, payload);
        if (!decoded.ok) return;
        apply(decoded.data);
        view.sync();
      });
    };
    on("room:event", SequencedFrame, (frame) => channel.receiveFrame(frame));
    on("run:turn_started", TurnStarted, (ref) => channel.receiveTurnStarted(ref));
    on("run:token_delta", TokenDelta, (delta) => channel.receiveTokenDelta(delta));
    on("run:turn_ended", TurnEnded, (ended) => channel.receiveTurnEnded(ended));
  }

  channel.connect();

  return {
    view,
    channel,
    send: (kind, payload, clientMsgId = uuidv7()) => {
      const entry = channel.beginCommand(kind, clientMsgId, payload);
      const timedOut = (): void => {
        channel.commandTimedOut(clientMsgId);
        view.sync();
      };
      view.sync();
      if (phoenixChannel === null) {
        timedOut();
        return clientMsgId;
      }
      phoenixChannel
        .push("command", { ...entry.payload, kind: entry.kind, client_msg_id: clientMsgId })
        .receive("ok", (reply: unknown) => {
          // Phoenix has cancelled the push timeout: an undecodable receipt, or one naming another command,
          // leaves this push's outcome unknown (retryable).
          const receipt = decodeWireValue(CommandReceipt, reply);
          if (receipt.ok && receipt.data.client_msg_id === clientMsgId) channel.commandAccepted(receipt.data);
          else channel.commandTimedOut(clientMsgId);
          view.sync();
        })
        .receive("error", (reply: unknown) => {
          const rejection = decodeWireValue(CommandRejection, reply);
          if (rejection.ok && rejection.data.client_msg_id === clientMsgId) channel.commandRejected(rejection.data);
          else channel.commandTimedOut(clientMsgId);
          view.sync();
        })
        .receive("timeout", timedOut);
      return clientMsgId;
    },
    onState: (listener) => {
      listeners.add(listener);
    },
    dispose: () => {
      attempt += 1;
      window.clearTimeout(rejoinTimer);
      window.clearTimeout(gapTimer);
      socket.off([openRef]);
      catchUp?.abort();
      leaveCurrent();
      listeners.clear();
    },
  };
}
