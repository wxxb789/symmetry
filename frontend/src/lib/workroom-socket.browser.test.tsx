import { createRoot } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import type { RoomEvent } from "./wire-schemas.ts";
import { createPortalSocket, connectWorkroom, type ConnectionState, type WorkroomConnection } from "./workroom-socket.ts";

type Message = [string | null, string | null, string, string, Record<string, unknown>];

/** A scripted Control endpoint behind a fake WebSocket transport (the real Phoenix client runs unmodified). */
class FakeServer {
  readonly transports: FakeTransport[] = [];
  readonly joins: Message[] = [];
  readonly commands: Message[] = [];

  get current(): FakeTransport {
    const transport = this.transports.at(-1);
    if (transport === undefined) throw new Error("no transport");
    return transport;
  }

  handle(message: Message): void {
    const [joinRef, ref, topic, event] = message;
    if (event === "phx_join") this.joins.push(message);
    else if (event === "phx_leave" || event === "heartbeat") this.current.receive([joinRef, ref, topic, "phx_reply", { status: "ok", response: {} }]);
    else this.commands.push(message);
  }

  reply(message: Message, status: "ok" | "error", response: unknown): void {
    const [joinRef, ref, topic] = message;
    this.current.receive([joinRef, ref, topic, "phx_reply", { status, response }]);
  }

  push(join: Message, event: string, payload: unknown): void {
    this.current.receive([join[0], null, join[2], event, payload as Record<string, unknown>]);
  }
}

let server = new FakeServer();

class FakeTransport {
  readonly endpoint: string;
  readyState = 0;
  binaryType = "arraybuffer";
  timeout = 0;
  bufferedAmount = 0;
  onopen: (() => void) | null = null;
  onclose: ((event: { code: number; wasClean: boolean }) => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  onerror: ((error: unknown) => void) | null = null;

  constructor(endpoint: string) {
    this.endpoint = endpoint;
    server.transports.push(this);
    setTimeout(() => {
      this.readyState = 1;
      this.onopen?.();
    }, 0);
  }

  send(data: string): void {
    server.handle(JSON.parse(data) as Message);
  }

  close(code = 1000): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    setTimeout(() => this.onclose?.({ code, wasClean: true }), 0);
  }

  /** The network drops the connection (no close handshake). */
  drop(): void {
    this.readyState = 3;
    this.onclose?.({ code: 1006, wasClean: false });
  }

  receive(message: Message): void {
    this.onmessage?.({ data: JSON.stringify(message) });
  }
}

function sleep(ms: number): Promise<undefined> {
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  return promise;
}

async function until<T>(read: () => T | undefined | false, ms = 3000): Promise<T> {
  const deadline = performance.now() + ms;
  for (;;) {
    const value = read();
    if (value !== undefined && value !== false) return value;
    if (performance.now() > deadline) throw new Error("condition not reached");
    await sleep(5);
  }
}

const WORKROOM = "0193ad10-0000-7000-8000-0000000000aa";
const USER = "0193ad10-0000-7000-8000-000000000001";
const USER2 = "0193ad10-0000-7000-8000-000000000002";

const event = (seq: number): RoomEvent => ({
  schema_version: "symmetry.v2.room_event",
  workroom_id: WORKROOM,
  seq,
  id: `0193ad11-0000-7000-8000-${String(seq).padStart(12, "0")}`,
  kind: "message",
  author_kind: "user",
  payload: { body: `body ${String(seq)}` },
  occurred_at: "2026-12-09T10:00:00Z",
});

const TURN = { run_id: "0193ad12-0000-7000-8000-0000000000cc", turn_id: "t1" };
/** The canonical `workroom_join` snapshot envelope Control sends on join. */
const snapshot = (cut: number): unknown => ({
  schema_version: "symmetry.v2.workroom_join",
  mode: "snapshot",
  workroom_id: WORKROOM,
  cut_seq: cut,
  redaction_version: 0,
  active_turns: [TURN],
  snapshot: {
    driver: { user_id: USER, revision: 1, execution_mode: "gdd", mode_generation: 1 },
    worktree_claim: null,
    contract_revision: { revision: 1, body: "Contract" },
    plan: [],
    gdd_stage: null,
    recent_events: Array.from({ length: cut }, (_, i) => event(i + 1)),
    finalized_turns: [],
  },
});

const cleanups: (() => void)[] = [];
afterEach(() => {
  for (const cleanup of cleanups.splice(0)) cleanup();
});

function open(): { connection: WorkroomConnection; states: ConnectionState[] } {
  server = new FakeServer();
  const socket = createPortalSocket({ transport: FakeTransport, reconnectAfterMs: () => 10, rejoinAfterMs: () => 10, timeout: 150 });
  socket.connect();
  const states: ConnectionState[] = [];
  const connection = createRoot((dispose) => {
    cleanups.push(() => {
      dispose();
      socket.disconnect();
    });
    return connectWorkroom("w1", { socket });
  });
  connection.onState((state) => states.push(state));
  cleanups.push(connection.dispose);
  return { connection, states };
}

describe("workroom socket adapter", () => {
  it("rejoins from the reducer's cursor after a transport drop, repairing a missed last event and a silent completion", async () => {
    const { connection, states } = open();
    const first = await until(() => server.joins[0]);
    expect(first[4]).toEqual({ after_seq: 0, redaction_version: 0, protocol_version: "2.0.0" });
    server.reply(first, "ok", snapshot(3));
    await until(() => states.at(-1) === "live");
    server.push(first, "room:event", event(4));
    server.push(first, "run:token_delta", { ...TURN, chunk_seq: 1, text: "partial" });
    expect(connection.channel.contiguousSeq).toBe(4);
    expect(connection.channel.streamingBuffers.size).toBe(1);

    // Event 5 commits and the turn completes silently while the connection is down.
    server.current.drop();
    await until(() => states.at(-1) === "offline");
    const second = await until(() => server.joins[1]);
    expect(second[4]).toEqual({ after_seq: 4, redaction_version: 0, protocol_version: "2.0.0" });
    expect(states.at(-1)).toBe("connecting");
    server.reply(second, "ok", { mode: "delta", cut_seq: 5, redaction_version: 0, active_turns: [], events: [event(5)] });
    await until(() => states.at(-1) === "live");
    expect(connection.channel.contiguousSeq).toBe(5);
    expect(connection.channel.streamingBuffers.size).toBe(0);
    // Phoenix's own rejoin of the failed channel (with its original params) never happens.
    await sleep(100);
    expect(server.joins).toHaveLength(2);

    server.current.drop();
    const third = await until(() => server.joins[2]);
    expect(third[4]).toEqual({ after_seq: 5, redaction_version: 0, protocol_version: "2.0.0" });
    server.reply(third, "ok", { mode: "delta", cut_seq: 5, redaction_version: 0, active_turns: [], events: [] });
    await until(() => states.at(-1) === "live");
    expect(connection.channel.phase).toBe("live");
    expect(server.joins).toHaveLength(3);
  });

  it("ignores a reply to an abandoned join attempt and reports live only for the current one", async () => {
    const { connection, states } = open();
    const first = await until(() => server.joins[0]);
    server.current.drop();
    const second = await until(() => server.joins[1]);
    server.reply(first, "ok", snapshot(9));
    expect(connection.channel.contiguousSeq).toBe(0);
    expect(states.at(-1)).toBe("connecting");
    server.reply(second, "ok", snapshot(2));
    await until(() => states.at(-1) === "live");
    expect(connection.channel.contiguousSeq).toBe(2);
  });

  it("surfaces a lost command receipt as unknown and retries it under the same client_msg_id on both sides of the ambiguity", async () => {
    const { connection } = open();
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(1));
    await until(() => connection.channel.phase === "live");
    const applied = new Map<string, unknown>();

    // Side A: the command never reached Control.
    const lost = connection.send("pause_takeover", { expected_mode_generation: 1 });
    server.commands.length = 0;
    await until(() => connection.channel.commands.get(lost)?.status === "unknown");
    expect(connection.channel.driver?.driver_user_id).toBe(USER);
    connection.send("pause_takeover", { expected_mode_generation: 7 }, lost);
    const retry = await until(() => server.commands[0]);
    expect(retry[3]).toBe("pause_takeover");
    expect(retry[4]).toMatchObject({ client_command_id: lost, expected_mode_generation: 1 });
    applied.set(lost, {
      client_msg_id: lost,
      status: "accepted",
      driver: { driver_user_id: USER2, driver_revision: 2, execution_mode: "interactive", mode_generation: 2 },
      intent_outcome: "superseded",
    });
    server.reply(retry, "ok", applied.get(lost));
    await until(() => connection.channel.commands.get(lost)?.status === "synced");
    expect(connection.channel.driver?.driver_user_id).toBe(USER2);

    // Side B: Control applied it but the receipt was lost; the retry reads back the original receipt.
    const unacked = connection.send("take_driver", { expected_driver_user_id: USER2, expected_driver_revision: 2 });
    const original = await until(() => server.commands.find((message) => message[4]["client_command_id"] === unacked));
    applied.set(unacked, { client_msg_id: unacked, status: "accepted", seq: 2 });
    await until(() => connection.channel.commands.get(unacked)?.status === "unknown");
    connection.send("take_driver", {}, unacked);
    const readback = await until(() => server.commands.filter((message) => message[4]["client_command_id"] === unacked)[1]);
    expect(readback[4]).toEqual(original[4]);
    server.reply(readback, "ok", applied.get(unacked));
    await until(() => connection.channel.commands.get(unacked)?.status === "synced");
    expect(applied.size).toBe(2);
    expect([...connection.channel.commands.values()].filter((command) => command.clientMsgId === unacked)).toHaveLength(1);
  });

  it("treats an undecodable ACK as an unknown outcome that a same-id retry can still settle", async () => {
    const { connection } = open();
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(1));
    await until(() => connection.channel.phase === "live");
    const id = connection.send("take_driver", { expected_driver_user_id: USER, expected_driver_revision: 1 });
    const push = await until(() => server.commands[0]);
    // Phoenix cancels the push timeout on any reply: a malformed receipt must not leave it pending forever.
    server.reply(push, "ok", { client_msg_id: id, status: "maybe" });
    await until(() => connection.channel.commands.get(id)?.status === "unknown");
    connection.send("take_driver", {}, id);
    const retry = await until(() => server.commands[1]);
    expect(retry[4]).toEqual(push[4]);
    server.reply(retry, "ok", { client_msg_id: id, status: "accepted" });
    await until(() => connection.channel.commands.get(id)?.status === "synced");
  });

  it("settles a push answered by an ACK or NACK naming another client_msg_id as unknown, leaving that other command alone", async () => {
    const { connection } = open();
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(1));
    await until(() => connection.channel.phase === "live");
    const first = connection.send("take_driver", { expected_driver_user_id: USER, expected_driver_revision: 1 });
    const second = connection.send("pause_takeover", { expected_mode_generation: 1 });
    const firstPush = await until(() => server.commands[0]);
    const secondPush = await until(() => server.commands[1]);
    // A structurally valid ACK for the wrong command must neither settle the other command nor wedge this one
    // (replies are handled synchronously, well inside the 150 ms push timeout).
    server.reply(firstPush, "ok", { client_msg_id: second, status: "accepted" });
    expect(connection.channel.commands.get(first)?.status).toBe("unknown");
    expect(connection.channel.commands.get(second)?.status).toBe("pending");
    server.reply(secondPush, "error", { client_msg_id: "not-the-push-id", error: "driver_revision_mismatch" });
    expect(connection.channel.commands.get(second)?.status).toBe("unknown");
    // Both remain retryable under their own ids.
    connection.send("take_driver", {}, first);
    const retry = await until(() => server.commands[2]);
    expect(retry[4]).toEqual(firstPush[4]);
    server.reply(retry, "ok", { client_msg_id: first, status: "accepted" });
    await until(() => connection.channel.commands.get(first)?.status === "synced");
    expect(connection.channel.commands.get(second)?.status).toBe("unknown");
  });

  it("leaves live on a server-sent phx_close and rejoins from the cursor, ignoring its own leaves", async () => {
    const { connection, states } = open();
    const first = await until(() => server.joins[0]);
    server.reply(first, "ok", snapshot(3));
    await until(() => states.at(-1) === "live");
    // Control closes the channel cleanly; the socket itself stays connected.
    server.current.receive([first[0], first[1], first[2], "phx_close", {}]);
    await until(() => states.includes("offline"));
    expect(connection.channel.phase).not.toBe("live");
    const second = await until(() => server.joins[1]);
    expect(second[4]).toEqual({ after_seq: 3, redaction_version: 0, protocol_version: "2.0.0" });
    server.reply(second, "ok", { mode: "delta", cut_seq: 3, redaction_version: 0, active_turns: [], events: [] });
    await until(() => states.at(-1) === "live");
    // The rejoin left the closed channel itself; that local close must not trigger another attempt.
    await sleep(100);
    expect(server.joins).toHaveLength(2);
    expect(connection.channel.phase).toBe("live");
  });

  it("connects on /socket, decodes Control's canonical nested snapshot, and speaks per-event channel mutations", async () => {
    const { connection, states } = open();
    expect(createPortalSocket().endPointURL()).toContain("/socket/websocket");
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", {
      schema_version: "symmetry.v2.workroom_join",
      mode: "snapshot",
      workroom_id: "0193ad10-1234-7abc-8def-0123456789ab",
      cut_seq: 2,
      redaction_version: 0,
      active_turns: [TURN],
      snapshot: {
        driver: { user_id: "0193ad10-0000-7000-8000-000000000001", revision: 3, execution_mode: "gdd", mode_generation: 2 },
        worktree_claim: null,
        contract_revision: { revision: 4, body: "contract" },
        plan: [],
        gdd_stage: { stage: "stage_2", state: "running", mode_generation: 2 },
        diff: null,
        artifacts: [],
        recent_events: [event(1), event(2)],
        finalized_turns: [],
      },
    });
    await until(() => states.at(-1) === "live");
    expect(connection.channel.driver).toEqual({
      driver_user_id: "0193ad10-0000-7000-8000-000000000001",
      driver_revision: 3,
      execution_mode: "gdd",
      mode_generation: 2,
    });
    server.push(join, "run:token_delta", { ...TURN, chunk_seq: 1, text: "hello " });
    server.push(join, "run:token_delta", { ...TURN, chunk_seq: 2, text: "world" });
    expect(connection.channel.streamingBuffers.get(`${TURN.run_id}:t1`)?.text).toBe("hello world");

    const msgId = connection.send("post_message", { body: "hi" });
    const msgPush = await until(() => server.commands[0]);
    expect(msgPush[3]).toBe("post_message");
    expect(msgPush[4]).toEqual({ body: "hi", client_msg_id: msgId });
    server.reply(msgPush, "ok", { seq: 3, event_id: "e3", client_msg_id: msgId, replayed: false });
    await until(() => connection.channel.commands.get(msgId)?.status === "synced");
    expect(connection.channel.commands.get(msgId)?.seq).toBe(3);

    const takeId = connection.send("take_driver", { expected_driver_user_id: "0193ad10-0000-7000-8000-000000000001", expected_driver_revision: 3 });
    const takePush = await until(() => server.commands[1]);
    expect(takePush[3]).toBe("take_driver");
    expect(takePush[4]).toMatchObject({ client_command_id: takeId, expected_driver_revision: 3 });
    server.reply(takePush, "error", { error: "driver_revision_mismatch" });
    await until(() => connection.channel.commands.get(takeId)?.status === "rejected");
    expect(connection.channel.commands.get(takeId)?.reason).toBe("driver_revision_mismatch");
  });

  it("fetches a browser ws-grant before connecting and refreshes it after expiry on reconnect", async () => {
    server = new FakeServer();
    const grants = [
      { token: "sym_ws_first_grant_payload.0123456789abcdef", expires_at: new Date(Date.now() - 1000).toISOString() },
      { token: "sym_ws_second_grant_payload.0123456789abcdef", expires_at: new Date(Date.now() + 120_000).toISOString() },
    ];
    let calls = 0;
    const connection = createRoot((dispose) => {
      cleanups.push(dispose);
      return connectWorkroom("w1", {
        fetchGrant: () => Promise.resolve(grants[calls++] ?? null),
        socketOptions: { transport: FakeTransport, reconnectAfterMs: () => 50, rejoinAfterMs: () => 50, timeout: 150 },
      });
    });
    cleanups.push(connection.dispose);
    const firstJoin = await until(() => server.joins[0]);
    expect(calls).toBe(1);
    expect(server.transports[0]?.endpoint).toContain("/socket/websocket");
    expect(server.transports[0]?.endpoint).toContain("token=sym_ws_first_grant_payload.0123456789abcdef");
    server.reply(firstJoin, "ok", snapshot(1));
    await until(() => connection.channel.phase === "live");

    // Transport drops after the first grant has expired: reconnect fetches the second grant.
    server.current.drop();
    const secondJoin = await until(() => server.joins[1]);
    expect(calls).toBeGreaterThanOrEqual(2);
    expect(server.transports.at(-1)?.endpoint).toContain("token=sym_ws_second_grant_payload.0123456789abcdef");
    server.reply(secondJoin, "ok", { mode: "delta", cut_seq: 1, redaction_version: 0, active_turns: [], events: [] });
    await until(() => connection.channel.phase === "live");
  });
});
