import { Socket, type Channel, type SocketConnectOption } from "phoenix";
import * as v from "valibot";
import { requestJson } from "./api.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";
import { uuidv7 } from "./uuidv7.ts";
import { decodeWireValue, scanWireJson } from "./wire-json.ts";
import {
  ChannelErrorReply,
  ChannelMutationAck,
  ChannelPostAck,
  CommandReceipt,
  CommandRejection,
  EventsPage,
  JoinReply,
  RoomDiffUpdated,
  RoomStateUpdated,
  SequencedFrame,
  SwitchReadback,
  TokenDelta,
  TurnEnded,
  TurnStarted,
  WsGrant,
  driverOf,
  RoomEvent,
} from "./wire-schemas.ts";
import { WorkroomChannel, type ChannelHost, type CommandKind } from "./workroom-channel.ts";
import { createWorkroomView, type WorkroomView } from "./workroom-store.ts";

const PhoenixMessage = v.tuple([v.nullable(v.string()), v.nullable(v.string()), v.string(), v.string(), v.unknown()]);
/** Delay before the reducer rejoins after a lost transport or failed join (per consecutive failure). */
export const REJOIN_BACKOFF_MS = [250, 1000, 2500, 5000, 10_000] as const;
/** Refresh a browser WS grant slightly before its server expiry. */
const GRANT_REFRESH_SKEW_MS = 10_000;

/** Text frames only; `scanWireJson` rejects an oversized frame before scanning it. */
function decodeFrame(raw: unknown, callback: (message: unknown) => void): void {
  if (typeof raw !== "string") return;
  const scanned = scanWireJson(raw);
  const decoded = scanned.ok ? decodeWireValue(PhoenixMessage, scanned.data) : null;
  if (decoded?.ok !== true) return;
  const [join_ref, ref, topic, event, payload] = decoded.data;
  callback({ join_ref, ref, topic, event, payload });
}

/** Fetches a short-lived browser WebSocket grant from Control (`POST /portal/api/ws-grant`). */
export async function fetchWsGrant(signal?: AbortSignal): Promise<WsGrant | null> {
  const result = await requestJson(WsGrant, "/portal/api/ws-grant", {
    method: "POST",
    ...(signal === undefined ? {} : { signal }),
  });
  return result.ok ? result.data : null;
}

export function createPortalSocket(options: Partial<SocketConnectOption> = {}): Socket {
  return new Socket("/socket", { ...options, decode: decodeFrame });
}

/**
 * Manages a shared authenticated portal socket backed by short-lived `/portal/api/ws-grant` tokens.
 * Each connect/reconnect refreshes the grant if missing or near expiry so Phoenix passes a fresh
 * `sym_ws_` token to `UserSocket.connect/3`.
 */
interface ManagedPortalSocket {
  readonly socket: Socket;
  readonly ensureConnected: () => Promise<boolean>;
  readonly refreshAndReconnect: () => Promise<boolean>;
  readonly disconnect: () => void;
}

let shared: ManagedPortalSocket | null = null;

function createManagedPortalSocket(
  fetchGrant: () => Promise<WsGrant | null>,
  socketOptions: Partial<SocketConnectOption> = {},
): ManagedPortalSocket {
  let currentToken: string | null = null;
  let expiresAtMs = 0;
  let inflight: Promise<boolean> | null = null;
  let disconnected = false;
  const isDisconnected = (): boolean => disconnected;
  const socket = createPortalSocket({
    ...socketOptions,
    params: () => (currentToken === null ? {} : { token: currentToken }),
  });
  const grantFresh = (): boolean => currentToken !== null && Date.now() + GRANT_REFRESH_SKEW_MS < expiresAtMs;

  const refresh = async (): Promise<boolean> => {
    if (isDisconnected()) return false;
    if (inflight !== null) return inflight;
    inflight = fetchGrant()
      .then((grant) => {
        if (isDisconnected() || grant === null) return false;
        currentToken = grant.token;
        const parsed = Date.parse(grant.expires_at);
        expiresAtMs = Number.isFinite(parsed) ? parsed : Date.now() + 60_000;
        return true;
      })
      .finally(() => {
        inflight = null;
      });
    return inflight;
  };

  const ensureConnected = async (): Promise<boolean> => {
    if (isDisconnected()) return false;
    if (socket.isConnected()) return true;
    if (!grantFresh()) {
      const ok = await refresh();
      if (!ok || isDisconnected()) return false;
    }
    if (!isDisconnected() && !socket.isConnected()) socket.connect();
    return true;
  };

  const refreshAndReconnect = async (): Promise<boolean> => {
    if (isDisconnected()) return false;
    if (!grantFresh()) {
      const ok = await refresh();
      if (!ok || isDisconnected()) return false;
    }
    if (!isDisconnected() && !socket.isConnected()) socket.connect();
    return true;
  };

  socket.onError(() => {
    if (!isDisconnected() && !grantFresh()) void refresh();
  });
  socket.onClose(() => {
    if (!isDisconnected() && !grantFresh()) void refresh();
  });

  const disconnect = (): void => {
    disconnected = true;
    currentToken = null;
    expiresAtMs = 0;
    socket.disconnect();
  };

  return { socket, ensureConnected, refreshAndReconnect, disconnect };
}

export function sharedPortalSocket(): ManagedPortalSocket {
  shared ??= createManagedPortalSocket(() => fetchWsGrant());
  return shared;
}

/** Disconnects and resets the shared portal socket without creating one if unused. */
export function disconnectSharedPortalSocket(): void {
  const current = shared;
  shared = null;
  current?.disconnect();
}

/** Builds the Control channel push payload for one Workroom command. */
function buildCommandPayload(kind: CommandKind, payload: Readonly<Record<string, unknown>>, clientMsgId: string): Record<string, unknown> {
  if (kind === "post_message") return { ...payload, client_msg_id: clientMsgId };
  return { ...payload, client_command_id: clientMsgId };
}

/**
 * Adapts Control's per-event channel `ok` reply (or the structured `CommandReceipt` used in harness
 * tests) into the reducer's `CommandReceipt`. Returns `null` if the reply is malformed or names a
 * different `client_msg_id`, leaving the command `unknown` (retryable).
 */
function normalizeCommandReply(
  kind: CommandKind,
  clientMsgId: string,
  reply: unknown,
  fallbackMode: "interactive" | "gdd" | "trigger",
): CommandReceipt | null {
  const direct = decodeWireValue(CommandReceipt, reply);
  if (direct.ok) return direct.data.client_msg_id === clientMsgId ? direct.data : null;
  if (typeof reply === "object" && reply !== null && "status" in reply && (reply as Record<string, unknown>)["status"] !== undefined) {
    const rawStatus = (reply as Record<string, unknown>)["status"];
    if (kind === "post_message" || kind === "take_driver" || kind === "pause_takeover") {
      // An explicit non-"accepted" status field on an envelope that looks like a CommandReceipt is malformed.
      if (rawStatus !== "accepted" && !("driver_revision" in reply) && !("event_seq" in reply) && !("seq" in reply)) return null;
    }
  }
  if (kind === "post_message") {
    const ack = decodeWireValue(ChannelPostAck, reply);
    if (!ack.ok) return null;
    if (ack.data.client_msg_id != null && ack.data.client_msg_id !== clientMsgId) return null;
    if (ack.data.seq === undefined && ack.data.event_id === undefined && ack.data.client_msg_id === undefined) return null;
    return { client_msg_id: clientMsgId, status: "accepted", ...(ack.data.seq === undefined ? {} : { seq: ack.data.seq }) };
  }
  const ack = decodeWireValue(ChannelMutationAck, reply);
  if (!ack.ok) return null;
  if (
    ack.data.driver_revision === undefined &&
    ack.data.mode_generation === undefined &&
    ack.data.event_seq === undefined &&
    ack.data.switch_id === undefined &&
    ack.data.approval_id === undefined
  ) {
    return null;
  }
  let driver: CommandReceipt["driver"];
  if (ack.data.event != null) {
    const decodedEvent = decodeWireValue(RoomEvent, ack.data.event);
    if (decodedEvent.ok) {
      const parsedDriver = driverOf(decodedEvent.data, fallbackMode);
      if (parsedDriver !== null) driver = parsedDriver;
    }
  }
  return {
    client_msg_id: clientMsgId,
    status: "accepted",
    ...(ack.data.event_seq === undefined ? {} : { seq: ack.data.event_seq }),
    ...(driver === undefined ? {} : { driver }),
    ...(ack.data.intent_outcome === undefined ? {} : { intent_outcome: ack.data.intent_outcome }),
    ...(ack.data.switch_id === undefined ? {} : { switch_id: ack.data.switch_id }),
    ...(ack.data.replayed === undefined ? {} : { replayed: ack.data.replayed }),
  };
}

/** Adapts Control's channel error reply (`{ error }` or `{ client_msg_id, error }`) into `CommandRejection`. */
function normalizeCommandRejection(clientMsgId: string, reply: unknown): CommandRejection | null {
  const direct = decodeWireValue(CommandRejection, reply);
  if (direct.ok) return direct.data.client_msg_id === clientMsgId ? direct.data : null;
  const channelError = decodeWireValue(ChannelErrorReply, reply);
  if (!channelError.ok) return null;
  if (channelError.data.client_msg_id !== undefined && channelError.data.client_msg_id !== clientMsgId) return null;
  return {
    client_msg_id: clientMsgId,
    error: channelError.data.error,
    ...(channelError.data.message === undefined ? {} : { message: channelError.data.message }),
  };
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

export interface ConnectWorkroomOptions {
  readonly socket?: Socket;
  readonly fetchGrant?: () => Promise<WsGrant | null>;
  readonly socketOptions?: Partial<SocketConnectOption>;
}

/**
 * Binds one `workroom:<id>` reducer to the socket. Every join attempt is a fresh Phoenix channel carrying
 * the reducer's cursor at that moment; Phoenix's own automatic rejoin (which would resend stale params) is
 * cancelled by leaving the failed channel, and the reducer rejoins from `contiguousSeq` instead.
 */
export function connectWorkroom(workroomId: string, options: ConnectWorkroomOptions = {}): WorkroomConnection {
  const managed =
    options.socket !== undefined
      ? null
      : options.fetchGrant !== undefined
        ? createManagedPortalSocket(options.fetchGrant, options.socketOptions)
        : sharedPortalSocket();
  const socket = options.socket ?? managed?.socket ?? sharedPortalSocket().socket;
  let disposed = false;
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
    if (disposed) return;
    attempt += 1;
    leaveCurrent();
    channel.connectionLost();
    view.sync();
    emit("offline");
    const delay = REJOIN_BACKOFF_MS[Math.min(failures, REJOIN_BACKOFF_MS.length - 1)];
    failures += 1;
    window.clearTimeout(rejoinTimer);
    rejoinTimer = window.setTimeout(() => {
      if (disposed) return;
      if (socket.isConnected()) {
        channel.connect();
        return;
      }
      awaitingOpen = true;
      if (managed !== null) {
        void managed.refreshAndReconnect().then((ok) => {
          if (!ok && !disposed) lost();
        });
      }
    }, delay);
  };

  const host: ChannelHost = {
    join: (afterSeq, redactionVersion) => {
      if (disposed) return;
      attempt += 1;
      const id = attempt;
      const current = (): boolean => id === attempt;
      window.clearTimeout(rejoinTimer);
      awaitingOpen = false;
      leaveCurrent();
      emit("connecting");
      const joined = socket.channel(`workroom:${workroomId}`, {
        protocol_version: PROTOCOL_VERSION,
        after_seq: afterSeq,
        redaction_version: redactionVersion,
      });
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
      const limit = Math.min(500, Math.max(1, toSeq - afterSeq));
      const query = new URLSearchParams({ after_seq: String(afterSeq), to_seq: String(toSeq), limit: String(limit) });
      void requestJson(EventsPage, `/api/v2/workrooms/${encodeURIComponent(workroomId)}/events?${query.toString()}`, { signal: controller.signal }).then((page) => {
        if (controller.signal.aborted) return;
        if (page.ok) channel.applyCatchUp(page.data.events);
        else channel.catchUpFailed();
        view.sync();
      });
    },
    fetchSwitch: (switchId) => {
      phoenixChannel?.push("room:get_switch", { switch_id: switchId }).receive("ok", (reply: unknown) => {
        const decoded = decodeWireValue(SwitchReadback, reply);
        if (disposed || !decoded.ok || decoded.data.switch === null) return;
        channel.applySwitchReadback(decoded.data.switch);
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
    on("room:diff_updated", RoomDiffUpdated, (payload) => {
      channel.receiveDiffUpdated(payload.diff ?? payload, payload.projection_version);
    });
    on("room:state_updated", RoomStateUpdated, (payload) => {
      channel.receiveRoomStateUpdated(payload);
    });
  }

  if (managed === null || socket.isConnected()) {
    channel.connect();
  } else {
    awaitingOpen = true;
    emit("connecting");
    void managed.ensureConnected().then((ok) => {
      if (disposed) return;
      if (!ok) {
        lost();
      } else if (socket.isConnected() && awaitingOpen) {
        awaitingOpen = false;
        channel.connect();
      }
    });
  }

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
        .push(entry.kind, buildCommandPayload(entry.kind, entry.payload, clientMsgId))
        .receive("ok", (reply: unknown) => {
          // Phoenix has cancelled the push timeout: an undecodable receipt, or one naming another command,
          // leaves this push's outcome unknown (retryable).
          const receipt = normalizeCommandReply(entry.kind, clientMsgId, reply, channel.driver?.execution_mode ?? "interactive");
          if (receipt !== null) channel.commandAccepted(receipt);
          else channel.commandTimedOut(clientMsgId);
          view.sync();
        })
        .receive("error", (reply: unknown) => {
          const rejection = normalizeCommandRejection(clientMsgId, reply);
          if (rejection !== null) channel.commandRejected(rejection);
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
      disposed = true;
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
