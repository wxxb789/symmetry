// Phoenix transport for one `workroom:<id>` channel. It is the reducer's ChannelHost:
// it joins with `{ after_seq, redaction_version }`, owns the 250 ms gap timer and the
// HTTP catch-up, and decodes every frame through the raw wire guard + valibot before
// the reducer sees it.
import { Socket, type Channel } from "phoenix";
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

let socket: Socket | null = null;

function sharedSocket(): Socket {
  if (socket !== null) return socket;
  socket = new Socket("/portal/socket", {
    // Phoenix would JSON.parse frames itself; route them through the wire guard instead.
    decode: (raw: string, callback: (message: unknown) => void) => {
      const scanned = scanWireJson(raw);
      const decoded = scanned.ok ? decodeWireValue(PhoenixMessage, scanned.data) : null;
      if (decoded?.ok !== true) return;
      const [join_ref, ref, topic, event, payload] = decoded.data;
      callback({ join_ref, ref, topic, event, payload });
    },
  });
  socket.connect();
  return socket;
}

export type ConnectionState = "connecting" | "live" | "offline";

export interface WorkroomConnection {
  readonly view: WorkroomView;
  readonly channel: WorkroomChannel;
  /** Sends a mutation with a fresh UUIDv7 client_msg_id (or the given one on retry). */
  readonly send: (kind: CommandKind, payload: Record<string, unknown>, clientMsgId?: string) => string;
  readonly onState: (listener: (state: ConnectionState) => void) => void;
  readonly dispose: () => void;
}

export function connectWorkroom(workroomId: string): WorkroomConnection {
  let phoenixChannel: Channel | null = null;
  let gapTimer: number | undefined;
  let catchUp: AbortController | null = null;
  const listeners = new Set<(state: ConnectionState) => void>();
  const emit = (state: ConnectionState): void => {
    for (const listener of listeners) listener(state);
  };

  const host: ChannelHost = {
    join: (afterSeq, redactionVersion) => {
      phoenixChannel?.leave();
      emit("connecting");
      const joined = sharedSocket().channel(`workroom:${workroomId}`, () => ({ after_seq: afterSeq, redaction_version: redactionVersion }));
      phoenixChannel = joined;
      bindEvents(joined);
      joined
        .join()
        .receive("ok", (reply: unknown) => {
          const decoded = decodeWireValue(JoinReply, reply);
          if (!decoded.ok) {
            emit("offline");
            return;
          }
          channel.applyJoinReply(decoded.data);
          view.sync();
          emit("live");
        })
        .receive("error", () => emit("offline"))
        .receive("timeout", () => emit("offline"));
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

  function bindEvents(target: Channel): void {
    const on = <S extends v.GenericSchema>(event: string, schema: S, apply: (data: v.InferOutput<S>) => void): void => {
      target.on(event, (payload: unknown) => {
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
      const body = typeof payload["body"] === "string" ? payload["body"] : null;
      channel.beginCommand(kind, clientMsgId, body);
      view.sync();
      phoenixChannel
        ?.push("command", { kind, client_msg_id: clientMsgId, ...payload })
        .receive("ok", (reply: unknown) => {
          const receipt = decodeWireValue(CommandReceipt, reply);
          if (receipt.ok) channel.commandAccepted(receipt.data);
          view.sync();
        })
        .receive("error", (reply: unknown) => {
          const rejection = decodeWireValue(CommandRejection, reply);
          if (rejection.ok) channel.commandRejected(rejection.data);
          view.sync();
        });
      return clientMsgId;
    },
    onState: (listener) => {
      listeners.add(listener);
    },
    dispose: () => {
      window.clearTimeout(gapTimer);
      catchUp?.abort();
      phoenixChannel?.leave();
      listeners.clear();
    },
  };
}
