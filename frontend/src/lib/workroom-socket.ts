import { Socket, type Channel, type SocketConnectOption } from "phoenix";
import * as v from "valibot";
import { protocolValidators } from "@symmetry/contracts/browser";
import { requestJson, type ApiError } from "./api.ts";
import { PROTOCOL_VERSION, wireErrorCode } from "./protocol.ts";
import { uuidv7 } from "./uuidv7.ts";
import { decodeWireValue, scanWireJson } from "./wire-json.ts";
import {
  DriverRequest,
  JoinReply,
  PauseTakeoverRequest,
  RedactEventRequest,
  RoomEvent,
  RoomStateUpdated,
  RunDriverReceipt,
  SequencedFrame,
  SwitchAgentRequest,
  TaskSwitchReceipt,
  TokenDelta,
  TurnEnded,
  TurnStarted,
  WireError,
  WorkroomApprovalReply,
  WorkroomMutationAck,
  WorkroomPlanReply,
  WorkroomRedactReceipt,
  WsGrant,
  driverOf,
  type CommandReceipt,
  type CommandRejection,
  type DriverState,
} from "./wire-schemas.ts";
import { WorkroomChannel, type ChannelHost, type CommandEntry, type CommandKind } from "./workroom-channel.ts";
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

const CHANNEL_COMMANDS: ReadonlySet<CommandKind> = new Set(["post_message", "approve_tool", "update_plan_item"]);

/** Builds and validates the channel push payload for a channel-only browser command. */
function buildChannelCommand(kind: CommandKind, payload: Readonly<Record<string, unknown>>, clientMsgId: string): Record<string, unknown> | null {
  if (kind === "post_message") {
    const raw: Record<string, unknown> = {
      body: payload["body"],
      client_msg_id: clientMsgId,
      ...(payload["thread_id"] === undefined ? {} : { thread_id: payload["thread_id"] }),
      ...(payload["readonly_targets"] === undefined ? {} : { readonly_targets: payload["readonly_targets"] }),
    };
    const validated = decodeWireValue(protocolValidators["post-message-request"], raw);
    return validated.ok ? validated.data : null;
  }
  if (kind === "approve_tool") {
    const validated = decodeWireValue(protocolValidators["approve-tool-request"], {
      approval_request_id: payload["approval_request_id"],
      decision: payload["decision"],
      client_command_id: clientMsgId,
    });
    return validated.ok ? validated.data : null;
  }
  if (kind === "update_plan_item") {
    const validated = decodeWireValue(protocolValidators["update-plan-item-request"], {
      item_key: payload["item_key"],
      state: payload["state"],
      client_command_id: clientMsgId,
    });
    return validated.ok ? validated.data : null;
  }
  return null;
}

function normalizeChannelReply(
  kind: CommandKind,
  clientMsgId: string,
  expectations: Readonly<Record<string, unknown>>,
  reply: unknown,
): CommandReceipt | null {
  if (kind === "post_message") {
    const decoded = decodeWireValue(WorkroomMutationAck, reply);
    if (!decoded.ok) return null;
    const ack = decoded.data;
    if (ack.client_msg_id != null && ack.client_msg_id !== clientMsgId) return null;
    return { client_msg_id: clientMsgId, status: "accepted", seq: ack.seq, replayed: ack.replayed };
  }
  if (kind === "approve_tool") {
    const decoded = decodeWireValue(WorkroomApprovalReply, reply);
    if (!decoded.ok) return null;
    const replyData = decoded.data;
    const expectedApprovalId = expectations["approval_request_id"];
    if (typeof expectedApprovalId === "string" && replyData.approval_id !== expectedApprovalId) return null;
    return {
      client_msg_id: clientMsgId,
      status: "accepted",
      seq: replyData.event?.seq ?? null,
      replayed: replyData.replayed,
    };
  }
  if (kind === "update_plan_item") {
    const decoded = decodeWireValue(WorkroomPlanReply, reply);
    if (!decoded.ok) return null;
    return { client_msg_id: clientMsgId, status: "accepted", seq: decoded.data.event_seq, replayed: decoded.data.replayed };
  }
  return null;
}

function normalizeChannelError(clientMsgId: string, reply: unknown): CommandRejection | null {
  const decoded = decodeWireValue(WireError, reply);
  if (!decoded.ok) return null;
  return {
    client_msg_id: clientMsgId,
    error: decoded.data.error,
    ...(decoded.data.detail === undefined ? {} : { message: decoded.data.detail }),
  };
}

function rejectionFromApiError(clientMsgId: string, error: ApiError): CommandRejection | null {
  if (error.kind !== "http") return null;
  const decoded = decodeWireValue(WireError, error.body);
  if (decoded.ok) {
    return {
      client_msg_id: clientMsgId,
      error: decoded.data.error,
      ...(decoded.data.detail === undefined ? {} : { message: decoded.data.detail }),
    };
  }
  const code = wireErrorCode(error.body);
  return code === null ? null : { client_msg_id: clientMsgId, error: code };
}

function eventDriver(event: unknown, fallbackMode: DriverState["execution_mode"]): { readonly driver?: DriverState; readonly seq?: number } {
  if (event === null || typeof event !== "object") return {};
  const decoded = decodeWireValue(RoomEvent, event);
  if (!decoded.ok) return {};
  const driver = driverOf(decoded.data, fallbackMode);
  return { ...(driver === null ? {} : { driver }), seq: decoded.data.seq };
}

function resolveTaskId(source: string | (() => string | null | undefined) | undefined, payload: Readonly<Record<string, unknown>>): string | null {
  const fromPayload = payload["task_id"];
  if (typeof fromPayload === "string" && fromPayload !== "") return fromPayload;
  if (typeof source === "string") return source === "" ? null : source;
  if (typeof source === "function") {
    const value = source();
    return typeof value === "string" && value !== "" ? value : null;
  }
  return null;
}

export type ConnectionState = "connecting" | "live" | "offline";

export interface WorkroomConnection {
  readonly view: WorkroomView;
  readonly channel: WorkroomChannel;
  /** Sends a command with a fresh UUIDv7 id, or retries `clientMsgId` with its original payload. */
  readonly send: (kind: CommandKind, payload: Record<string, unknown>, clientMsgId?: string) => string;
  readonly onState: (listener: (state: ConnectionState) => void) => void;
  readonly dispose: () => void;
}

export interface ConnectWorkroomOptions {
  readonly socket?: Socket;
  readonly fetchGrant?: () => Promise<WsGrant | null>;
  readonly socketOptions?: Partial<SocketConnectOption>;
  /** Task id (or reactive getter) used for the HTTP-only driver/switch command endpoints. */
  readonly taskId?: string | (() => string | null | undefined);
}

/**
 * Binds one `workroom:<id>` reducer to the socket. Every join attempt is a fresh Phoenix channel carrying
 * the reducer's watermark; Phoenix's own automatic rejoin is cancelled by leaving the failed channel.
 * Browser commands with HTTP endpoints use fetch with the protocol header; channel-only commands use
 * their typed Phoenix pushes.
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
  const listeners = new Set<(state: ConnectionState) => void>();
  const httpControllers = new Set<AbortController>();
  const emit = (state: ConnectionState): void => {
    for (const listener of listeners) listener(state);
  };

  const leaveCurrent = (): void => {
    const stale = phoenixChannel;
    phoenixChannel = null;
    stale?.leave();
  };

  /** Abandons the current attempt (fencing its callbacks) and schedules a rejoin from the reducer's watermark. */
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
          channel.applyJoinReply(decoded.data);
          view.sync();
          if (requestAttempt === attempt && channel.phase === "live") {
            failures = 0;
            emit("live");
          }
        })
        .receive("error", () => {
          if (!disposed && requestAttempt === attempt) lost();
        })
        .receive("timeout", () => {
          if (!disposed && requestAttempt === attempt) lost();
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
        if (!decoded.ok) {
          channel.receiveUndecodableFrame();
          view.sync();
          return;
        }
        apply(decoded.data);
        view.sync();
      });
    };
    on("room:event", SequencedFrame, (frame) => channel.receiveFrame(frame));
    on("run:token_delta", TokenDelta, (delta) => channel.receiveTokenDelta(delta));
    on("run:turn_ended", TurnEnded, (ended) => channel.receiveTurnEnded(ended));
    on("run:turn_started", TurnStarted, (ref) => channel.receiveTurnStarted(ref));
    on("room:state_updated", RoomStateUpdated, (payload) => channel.receiveRoomStateUpdated(payload));
  }

  const rejectLocally = (clientMsgId: string, error: "invalid_request" | "invalid_param"): void => {
    channel.commandRejected({ client_msg_id: clientMsgId, error });
    view.sync();
  };

  const sendHttpCommand = async (kind: CommandKind, entry: CommandEntry): Promise<void> => {
    const clientMsgId = entry.clientMsgId;
    const payload = entry.payload;
    const controller = new AbortController();
    httpControllers.add(controller);
    const finish = (): void => {
      httpControllers.delete(controller);
    };
    try {
      if (kind === "take_driver" || kind === "pause_takeover") {
        const taskId = resolveTaskId(options.taskId, payload);
        if (taskId === null) {
          finish();
          rejectLocally(clientMsgId, "invalid_param");
          return;
        }
        const raw =
          kind === "take_driver"
            ? {
                task_id: taskId,
                ...(payload["expected_driver_user_id"] === undefined ? {} : { expected_driver_user_id: payload["expected_driver_user_id"] }),
                expected_driver_revision: payload["expected_driver_revision"],
                client_command_id: clientMsgId,
              }
            : {
                task_id: taskId,
                expected_driver_revision: payload["expected_driver_revision"],
                expected_mode_generation: payload["expected_mode_generation"],
                client_command_id: clientMsgId,
              };
        const validated = decodeWireValue(kind === "take_driver" ? DriverRequest : PauseTakeoverRequest, raw);
        if (!validated.ok) {
          finish();
          rejectLocally(clientMsgId, "invalid_request");
          return;
        }
        const path = kind === "take_driver" ? "driver" : "pause-takeover";
        const result = await requestJson(RunDriverReceipt, `/api/v2/tasks/${encodeURIComponent(taskId)}/${path}`, {
          method: "POST",
          body: validated.data,
          signal: controller.signal,
        });
        if (disposed || controller.signal.aborted) return;
        if (result.ok) {
          const fromEvent = eventDriver(result.data.event, channel.driver?.execution_mode ?? "interactive");
          channel.commandAccepted({
            client_msg_id: clientMsgId,
            status: "accepted",
            seq: fromEvent.seq ?? result.data.event_seq,
            replayed: result.data.replayed,
            ...(fromEvent.driver === undefined ? {} : { driver: fromEvent.driver }),
          });
        } else {
          const rejection = rejectionFromApiError(clientMsgId, result.error);
          if (rejection !== null) channel.commandRejected(rejection);
          else channel.commandTimedOut(clientMsgId);
        }
        view.sync();
        return;
      }
      if (kind === "switch_agent") {
        const taskId = resolveTaskId(options.taskId, payload);
        if (taskId === null) {
          finish();
          rejectLocally(clientMsgId, "invalid_param");
          return;
        }
        const validated = decodeWireValue(SwitchAgentRequest, {
          task_id: taskId,
          from_run_id: payload["from_run_id"],
          to_agent_profile: payload["to_agent_profile"],
          expected_driver_revision: payload["expected_driver_revision"],
          ...(payload["source_session_id"] === undefined ? {} : { source_session_id: payload["source_session_id"] }),
          client_command_id: clientMsgId,
        });
        if (!validated.ok) {
          finish();
          rejectLocally(clientMsgId, "invalid_request");
          return;
        }
        const result = await requestJson(TaskSwitchReceipt, `/api/v2/tasks/${encodeURIComponent(taskId)}/switch`, {
          method: "POST",
          body: validated.data,
          signal: controller.signal,
        });
        if (disposed || controller.signal.aborted) return;
        if (result.ok) {
          const fromEvent = eventDriver(result.data.event, channel.driver?.execution_mode ?? "interactive");
          channel.commandAccepted({
            client_msg_id: clientMsgId,
            status: "accepted",
            seq: fromEvent.seq ?? null,
            switch_id: result.data.switch_id,
            replayed: result.data.replayed,
            ...(fromEvent.driver === undefined ? {} : { driver: fromEvent.driver }),
          });
        } else {
          const rejection = rejectionFromApiError(clientMsgId, result.error);
          if (rejection !== null) channel.commandRejected(rejection);
          else channel.commandTimedOut(clientMsgId);
        }
        view.sync();
        return;
      }
      if (kind === "redact_event") {
        const seq = payload["seq"];
        if (typeof seq !== "number" || !Number.isSafeInteger(seq) || seq < 1) {
          finish();
          rejectLocally(clientMsgId, "invalid_param");
          return;
        }
        const validated = decodeWireValue(RedactEventRequest, {
          seq,
          ...(payload["reason"] === undefined ? {} : { reason: payload["reason"] }),
          client_command_id: clientMsgId,
        });
        if (!validated.ok) {
          finish();
          rejectLocally(clientMsgId, "invalid_request");
          return;
        }
        const result = await requestJson(
          WorkroomRedactReceipt,
          `/api/v2/workrooms/${encodeURIComponent(workroomId)}/events/${String(seq)}/redact`,
          { method: "POST", body: validated.data, signal: controller.signal },
        );
        if (disposed || controller.signal.aborted) return;
        if (result.ok) {
          channel.commandAccepted({
            client_msg_id: clientMsgId,
            status: "accepted",
            seq: result.data.event?.seq ?? null,
            replayed: result.data.replayed,
          });
          channel.noteRedactionVersion(result.data.redaction_version);
        } else {
          const rejection = rejectionFromApiError(clientMsgId, result.error);
          if (rejection !== null) channel.commandRejected(rejection);
          else channel.commandTimedOut(clientMsgId);
        }
        view.sync();
        return;
      }
      finish();
      rejectLocally(clientMsgId, "invalid_request");
    } catch {
      if (!disposed && !controller.signal.aborted) {
        channel.commandTimedOut(clientMsgId);
        view.sync();
      }
    } finally {
      finish();
    }
  };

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
      view.sync();
      const timedOut = (): void => {
        channel.commandTimedOut(clientMsgId);
        view.sync();
      };
      if (!CHANNEL_COMMANDS.has(kind)) {
        void sendHttpCommand(kind, entry);
        return clientMsgId;
      }
      const pushPayload = buildChannelCommand(kind, entry.payload, clientMsgId);
      if (pushPayload === null) {
        rejectLocally(clientMsgId, "invalid_request");
        return clientMsgId;
      }
      if (phoenixChannel === null) {
        timedOut();
        return clientMsgId;
      }
      phoenixChannel
        .push(kind, pushPayload)
        .receive("ok", (reply: unknown) => {
          const receipt = normalizeChannelReply(kind, clientMsgId, entry.payload, reply);
          if (receipt !== null) channel.commandAccepted(receipt);
          else channel.commandTimedOut(clientMsgId);
          view.sync();
        })
        .receive("error", (reply: unknown) => {
          const rejection = normalizeChannelError(clientMsgId, reply);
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
      socket.off([openRef]);
      for (const controller of httpControllers) controller.abort();
      httpControllers.clear();
      leaveCurrent();
      listeners.clear();
    },
  };
}
