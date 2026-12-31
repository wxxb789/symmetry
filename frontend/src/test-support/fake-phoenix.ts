/**
 * An in-process Phoenix V2 server behind the socket's `transport` seam. Connecting, closing and replies run
 * on microtasks, so tests await messages instead of sleeping and fake timers drive only client timers.
 *
 * Pass `server.transport` as `socketOptions.transport` / `createPortalSocket({ transport })`, or call
 * `server.install()` when the code under test builds its own socket. In node also stub the browser globals.
 */
import { vi } from "vitest";

export interface PhoenixMessage {
  readonly joinRef: string | null;
  readonly ref: string | null;
  readonly topic: string;
  readonly event: string;
  readonly payload: Record<string, unknown>;
}

type Frame = [string | null, string | null, string, string, unknown];

export interface FakePhoenix {
  readonly transport: new (endpoint: string) => WebSocket;
  readonly install: () => void;
  /** Endpoint URL of every connection attempt, oldest first. */
  readonly connections: readonly string[];
  /** Every client message except heartbeats and leaves, oldest first. */
  readonly received: readonly PhoenixMessage[];
  /** The next not yet taken client message with this event (`phx_join` for joins). */
  readonly next: (event: string) => Promise<PhoenixMessage>;
  readonly reply: (to: PhoenixMessage, status: "ok" | "error", response?: unknown) => void;
  /** A server push on the channel that `join` opened. */
  readonly push: (join: PhoenixMessage, event: string, payload: unknown) => void;
  /** Sends a raw text frame, e.g. a malformed one. */
  readonly raw: (data: string) => void;
  /** Loses the current connection uncleanly. */
  readonly drop: () => void;
}

export function fakePhoenix(): FakePhoenix {
  const connections: string[] = [];
  const received: PhoenixMessage[] = [];
  const taken = new Set<PhoenixMessage>();
  const waiters: { event: string; resolve: (message: PhoenixMessage) => void }[] = [];
  let current: Transport | null = null;

  const send = (frame: Frame): void => current?.onmessage?.({ data: JSON.stringify(frame) });

  const accept = (data: string): void => {
    const [joinRef, ref, topic, event, payload] = JSON.parse(data) as Frame;
    if (event === "heartbeat" || event === "phx_leave") {
      queueMicrotask(() => send([joinRef, ref, topic, "phx_reply", { status: "ok", response: {} }]));
      return;
    }
    const message: PhoenixMessage = { joinRef, ref, topic, event, payload: payload as Record<string, unknown> };
    received.push(message);
    const index = waiters.findIndex((waiter) => waiter.event === event);
    if (index === -1) return;
    taken.add(message);
    waiters.splice(index, 1)[0]?.resolve(message);
  };

  const adopt = (connection: Transport): void => {
    current = connection;
  };

  class Transport {
    readyState = 0;
    binaryType = "arraybuffer";
    timeout = 0;
    bufferedAmount = 0;
    onopen: (() => void) | null = null;
    onclose: ((event: { code: number; wasClean: boolean }) => void) | null = null;
    onmessage: ((event: { data: string }) => void) | null = null;
    onerror: ((error: unknown) => void) | null = null;

    constructor(endpoint: string) {
      connections.push(endpoint);
      adopt(this);
      queueMicrotask(() => {
        if (this.readyState !== 0) return;
        this.readyState = 1;
        this.onopen?.();
      });
    }

    send(data: string): void {
      accept(data);
    }

    close(code = 1000): void {
      if (this.readyState === 3) return;
      this.readyState = 3;
      queueMicrotask(() => this.onclose?.({ code, wasClean: true }));
    }
  }

  const transport = Transport as unknown as FakePhoenix["transport"];
  return {
    transport,
    install: () => void vi.stubGlobal("WebSocket", transport),
    connections,
    received,
    next: (event) => {
      const ready = received.find((message) => message.event === event && !taken.has(message));
      if (ready !== undefined) {
        taken.add(ready);
        return Promise.resolve(ready);
      }
      const waiter = Promise.withResolvers<PhoenixMessage>();
      waiters.push({ event, resolve: waiter.resolve });
      return waiter.promise;
    },
    reply: (to, status, response = {}) => send([to.joinRef, to.ref, to.topic, "phx_reply", { status, response }]),
    push: (join, event, payload) => send([join.joinRef, null, join.topic, event, payload]),
    raw: (data) => current?.onmessage?.({ data }),
    drop: () => {
      if (current === null || current.readyState === 3) return;
      current.readyState = 3;
      current.onclose?.({ code: 1006, wasClean: false });
    },
  };
}
