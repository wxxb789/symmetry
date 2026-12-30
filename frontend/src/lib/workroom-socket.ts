import { Socket, type Channel, type SocketConnectOption } from "phoenix";
import * as v from "valibot";
import { requestJson } from "./api.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";
import { createLiveWorkroom, type LiveWorkroom, type RoomInbox, type RoomTransport } from "./live-workroom.ts";
import { decodeWireValue, scanWireJson } from "./wire-json.ts";
import {
  EventsPage,
  JoinReply,
  PhoenixFrame,
  RoomStateUpdated,
  SequencedFrame,
  TokenDelta,
  TurnEnded,
  TurnStarted,
  WsGrant,
} from "./contract.ts";

/** Delay before the reducer rejoins after a lost transport or failed join (per consecutive failure). */
export const REJOIN_BACKOFF_MS = [250, 1000, 2500, 5000, 10_000] as const;
/** Refresh a browser WS grant slightly before its server expiry. */
const GRANT_REFRESH_SKEW_MS = 10_000;

/** Text frames only; `scanWireJson` rejects an oversized frame before scanning it. */
function decodeFrame(raw: unknown, callback: (message: unknown) => void): void {
  if (typeof raw !== "string") return;
  const scanned = scanWireJson(raw);
  const decoded = scanned.ok ? decodeWireValue(PhoenixFrame, scanned.data) : null;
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

export interface ConnectWorkroomOptions {
  readonly socket?: Socket;
  readonly fetchGrant?: () => Promise<WsGrant | null>;
  readonly socketOptions?: Partial<SocketConnectOption>;
  /** The bound task for the HTTP driver/switch command endpoints, once known. */
  readonly taskId?: () => string | null;
}

/**
 * The Phoenix adapter of the room transport: `workroom:<id>` over the portal socket, HTTP for history and
 * the task commands. Every join attempt is a fresh Phoenix channel carrying the room's watermark;
 * Phoenix's own automatic rejoin is cancelled by leaving the failed channel.
 */
function phoenixTransport(workroomId: string, options: ConnectWorkroomOptions, inbox: RoomInbox): RoomTransport {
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
  let openRef: string | null = null;
  const httpControllers = new Set<AbortController>();

  const leaveCurrent = (): void => {
    const stale = phoenixChannel;
    phoenixChannel = null;
    stale?.leave();
  };

  /** Abandons the current attempt (fencing its callbacks) and schedules a rejoin from the room's watermark. */
  const lost = (): void => {
    if (disposed) return;
    attempt += 1;
    leaveCurrent();
    inbox.lost();
    const delay = REJOIN_BACKOFF_MS[Math.min(failures, REJOIN_BACKOFF_MS.length - 1)];
    failures += 1;
    window.clearTimeout(rejoinTimer);
    rejoinTimer = window.setTimeout(() => {
      if (disposed) return;
      if (socket.isConnected()) {
        inbox.rejoin();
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

  const bindEvents = (target: Channel, current: () => boolean): void => {
    const on = <S extends v.GenericSchema>(event: string, schema: S, apply: (data: v.InferOutput<S>) => void): void => {
      target.on(event, (payload: unknown) => {
        if (!current()) return;
        const decoded = decodeWireValue(schema, payload);
        if (decoded.ok) apply(decoded.data);
        else inbox.undecodable();
      });
    };
    on("room:event", SequencedFrame, inbox.frame);
    on("run:token_delta", TokenDelta, inbox.tokenDelta);
    on("run:turn_ended", TurnEnded, inbox.turnEnded);
    on("run:turn_started", TurnStarted, inbox.turnStarted);
    on("room:state_updated", RoomStateUpdated, inbox.stateUpdated);
  };

  return {
    open: () => {
      openRef = socket.onOpen(() => {
        if (!awaitingOpen) return;
        awaitingOpen = false;
        inbox.rejoin();
      });
      if (managed === null || socket.isConnected()) {
        inbox.rejoin();
        return;
      }
      awaitingOpen = true;
      inbox.connecting();
      void managed.ensureConnected().then((ok) => {
        if (disposed) return;
        if (!ok) {
          lost();
        } else if (socket.isConnected() && awaitingOpen) {
          awaitingOpen = false;
          inbox.rejoin();
        }
      });
    },
    join: (afterSeq, redactionVersion) => {
      if (disposed) return;
      attempt += 1;
      const id = attempt;
      const current = (): boolean => id === attempt;
      window.clearTimeout(rejoinTimer);
      awaitingOpen = false;
      leaveCurrent();
      inbox.connecting();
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
          if (inbox.joined(decoded.data)) failures = 0;
        })
        .receive("error", () => {
          if (current()) lost();
        })
        .receive("timeout", () => {
          if (current()) lost();
        });
    },
    pullSnapshot: () => {
      if (disposed) return;
      const target = phoenixChannel;
      const requestAttempt = attempt;
      if (target === null) {
        lost();
        return;
      }
      target
        .push("pull_events", { after_seq: 0 })
        .receive("ok", (reply: unknown) => {
          if (disposed || requestAttempt !== attempt) return;
          const decoded = decodeWireValue(JoinReply, reply);
          if (!decoded.ok || decoded.data.mode !== "snapshot") {
            lost();
            return;
          }
          if (inbox.joined(decoded.data)) failures = 0;
        })
        .receive("error", () => {
          if (!disposed && requestAttempt === attempt) lost();
        })
        .receive("timeout", () => {
          if (!disposed && requestAttempt === attempt) lost();
        });
    },
    history: async (fromSeq, toSeq, signal) => {
      const limit = Math.min(500, Math.max(1, toSeq - fromSeq + 1));
      const query = new URLSearchParams({ after_seq: String(fromSeq - 1), to_seq: String(toSeq), limit: String(limit) });
      const url = `/api/v2/workrooms/${encodeURIComponent(workroomId)}/events?${query.toString()}`;
      const page = await requestJson(EventsPage, url, { signal });
      return page.ok ? page.data : null;
    },
    post: async (url, reply, body) => {
      const controller = new AbortController();
      httpControllers.add(controller);
      try {
        const result = await requestJson(reply, url, { method: "POST", body, signal: controller.signal });
        return disposed || controller.signal.aborted ? null : result;
      } catch (error) {
        if (disposed || controller.signal.aborted) return null;
        throw error;
      } finally {
        httpControllers.delete(controller);
      }
    },
    push: (event, payload, settle) => {
      if (phoenixChannel === null) {
        settle({ status: "timeout" });
        return;
      }
      phoenixChannel
        .push(event, payload)
        .receive("ok", (reply: unknown) => settle({ status: "ok", reply }))
        .receive("error", (reply: unknown) => settle({ status: "error", reply }))
        .receive("timeout", () => settle({ status: "timeout" }));
    },
    close: () => {
      disposed = true;
      attempt += 1;
      window.clearTimeout(rejoinTimer);
      if (openRef !== null) socket.off([openRef]);
      for (const controller of httpControllers) controller.abort();
      httpControllers.clear();
      leaveCurrent();
    },
  };
}

/** One live Workroom over the Phoenix adapter. */
export function connectWorkroom(workroomId: string, options: ConnectWorkroomOptions = {}): LiveWorkroom {
  return createLiveWorkroom({
    workroomId,
    taskId: options.taskId,
    transport: (inbox) => phoenixTransport(workroomId, options, inbox),
  });
}
