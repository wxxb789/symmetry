import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { RoomEvent, RoomStateUpdated, SequencedFrame } from "./wire-schemas.ts";
import { createPortalSocket, connectWorkroom, type ConnectionState, type WorkroomConnection } from "./workroom-socket.ts";

type Message = [string | null, string | null, string, string, Record<string, unknown>];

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

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), { status, headers: { "content-type": "application/json" } });
}

interface HttpCall {
  readonly url: string;
  readonly method: string;
  readonly headers: Record<string, string>;
  readonly body: unknown;
}

function mockFetch(handler: (call: HttpCall) => Promise<Response> | Response): HttpCall[] {
  const calls: HttpCall[] = [];
  vi.spyOn(window, "fetch").mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    const headers = new Headers(init?.headers);
    const body = typeof init?.body === "string" ? (JSON.parse(init.body) as unknown) : undefined;
    const call: HttpCall = { url, method: init?.method ?? "GET", headers: Object.fromEntries(headers.entries()), body };
    calls.push(call);
    return Promise.resolve(handler(call));
  });
  return calls;
}

const WORKROOM = "0193ad10-0000-7000-8000-0000000000aa";
const TASK = "0193ad10-0000-7000-8000-0000000000bb";
const USER = "0193ad10-0000-7000-8000-000000000001";
const USER2 = "0193ad10-0000-7000-8000-000000000002";
const RUN = "0193ad12-0000-7000-8000-0000000000cc";
const APPROVAL = "0193ad15-0000-7000-8000-0000000000ee";
const SWITCH = "0193ad16-0000-7000-8000-0000000000ff";
const TURN = { run_id: RUN, turn_id: "t1" };

const event = (seq: number, overrides: Partial<RoomEvent> = {}): RoomEvent =>
  ({
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: `0193ad11-0000-7000-8000-${String(seq).padStart(12, "0")}`,
    kind: "message",
    author_kind: "user",
    author_user_id: USER,
    payload: { body: `body ${String(seq)}` },
    occurred_at: "2026-12-09T10:00:00Z",
    ...overrides,
  }) as RoomEvent;

const driverChanged = (seq: number, revision: number, userId = USER2): RoomEvent =>
  event(seq, {
    kind: "driver_changed",
    author_kind: "system",
    payload: {
      previous_driver_user_id: USER,
      driver_user_id: userId,
      driver_revision: revision,
      mode_generation: 1,
      execution_mode: "interactive",
      reason: "takeover",
    },
  });

const snapshot = (roomSeq: number, overrides: { redaction_version?: number; recent_events?: SequencedFrame[] } = {}): unknown => ({
  schema_version: "symmetry.v2.workroom_join",
  mode: "snapshot",
  workroom_id: WORKROOM,
  room_seq: roomSeq,
  state_version: 1,
  redaction_version: overrides.redaction_version ?? 0,
  active_turns: [TURN],
  snapshot: {
    driver: { user_id: USER, revision: 1, execution_mode: "gdd", mode_generation: 1 },
    worktree_claim: null,
    contract_revision: { revision: 1, body: "Contract" },
    plan: [],
    gdd_stage: null,
    active_runs: [],
    pending_approvals: [],
    diff: null,
    artifacts: [],
    recent_events: overrides.recent_events ?? Array.from({ length: roomSeq }, (_, index) => event(index + 1)),
    finalized_turns: [],
    latest_switch: null,
  },
});

const delta = (
  roomSeq: number,
  events: SequencedFrame[] = [],
  overrides: { redaction_version?: number; active_turns?: { run_id: string; turn_id: string }[] } = {},
): unknown => ({
  schema_version: "symmetry.v2.workroom_join",
  mode: "delta",
  workroom_id: WORKROOM,
  room_seq: roomSeq,
  state_version: 1,
  redaction_version: overrides.redaction_version ?? 0,
  active_turns: overrides.active_turns ?? [],
  events,
  projection: {
    state_version: 1,
    driver: null,
    worktree_claim: null,
    active_runs: [],
    gdd_stage: null,
    plan: [],
    diff: null,
    pending_approvals: [],
    latest_switch: null,
  },
});

const cleanups: (() => void)[] = [];
afterEach(() => {
  for (const cleanup of cleanups.splice(0)) cleanup();
  vi.restoreAllMocks();
});

function open(options: { taskId?: string | ((() => string | null | undefined) | undefined) } = {}): {
  connection: WorkroomConnection;
  states: ConnectionState[];
} {
  server = new FakeServer();
  const socket = createPortalSocket({ transport: FakeTransport, reconnectAfterMs: () => 10, rejoinAfterMs: () => 10, timeout: 150 });
  socket.connect();
  const states: ConnectionState[] = [];
  const connection = createRoot((dispose) => {
    cleanups.push(() => {
      dispose();
      socket.disconnect();
    });
    return connectWorkroom(WORKROOM, {
      socket,
      ...(options.taskId === undefined ? {} : { taskId: options.taskId ?? TASK }),
    });
  });
  connection.onState((state) => states.push(state));
  cleanups.push(connection.dispose);
  return { connection, states };
}

const findPullEvents = (from = 0): Message | undefined => server.commands.slice(from).find((message) => message[3] === "pull_events");

describe("workroom socket adapter", () => {
  it("joins with protocol 2.1.0 and watermarks, rejoins from roomSeq, and repairs a silent turn completion", async () => {
    const { connection, states } = open();
    const first = await until(() => server.joins[0]);
    expect(first[4]).toEqual({ protocol_version: "2.1.0", after_seq: 0, redaction_version: 0 });
    server.reply(first, "ok", snapshot(3));
    await until(() => states.at(-1) === "live");
    expect(connection.channel.roomSeq).toBe(3);
    expect(connection.channel.stateVersion).toBe(1);

    server.push(first, "room:event", event(4));
    server.push(first, "run:token_delta", { ...TURN, chunk_seq: 1, text: "partial" });
    expect(connection.channel.roomSeq).toBe(4);
    expect(connection.channel.streamingBuffers.size).toBe(1);

    server.current.drop();
    await until(() => states.at(-1) === "offline");
    const second = await until(() => server.joins[1]);
    expect(second[4]).toEqual({ protocol_version: "2.1.0", after_seq: 4, redaction_version: 0 });
    server.reply(second, "ok", delta(5, [event(5)], { active_turns: [] }));
    await until(() => states.at(-1) === "live");
    expect(connection.channel.roomSeq).toBe(5);
    expect(connection.channel.streamingBuffers.size).toBe(0);

    server.current.receive([second[0], second[1], second[2], "phx_close", {}]);
    await until(() => states.includes("offline"));
    const third = await until(() => server.joins[2]);
    expect(third[4]).toEqual({ protocol_version: "2.1.0", after_seq: 5, redaction_version: 0 });
    server.reply(third, "ok", delta(5, []));
    await until(() => states.at(-1) === "live");
    await sleep(60);
    expect(server.joins).toHaveLength(3);
  });

  it("requests one pull_events snapshot replacement for a gap, coalescing a burst of gaps and undecodable frames", async () => {
    const { connection, states } = open();
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(2));
    await until(() => states.at(-1) === "live");

    server.push(join, "room:event", event(4));
    const pull = await until(() => findPullEvents(0));
    expect(pull[3]).toBe("pull_events");
    expect(pull[4]).toEqual({ after_seq: 0 });
    expect(connection.channel.roomSeq).toBe(2);
    expect(connection.channel.entries).toEqual([]);
    expect(connection.channel.phase).toBe("joining");

    server.push(join, "room:event", event(5));
    server.push(join, "room:event", { decoded: "definitely not a frame" });
    await sleep(30);
    expect(server.commands.filter((message) => message[3] === "pull_events")).toHaveLength(1);
    expect(connection.channel.phase).toBe("joining");

    server.reply(pull, "ok", snapshot(5));
    await until(() => states.at(-1) === "live");
    expect(connection.channel.roomSeq).toBe(5);
    expect(connection.channel.entries.map((entry) => entry.seq)).toEqual([1, 2, 3, 4, 5]);

    server.push(join, "room:event", { malformed: true });
    const secondPull = await until(() => findPullEvents(1));
    server.reply(secondPull, "ok", snapshot(6));
    await until(() => connection.channel.roomSeq === 6 && connection.channel.phase === "live");
    expect(connection.channel.entries.at(-1)?.seq).toBe(6);
  });

  it("replaces the view when room:state_updated carries a newer redaction_version", async () => {
    const { connection, states } = open();
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(2));
    await until(() => states.at(-1) === "live");
    const update: RoomStateUpdated = {
      workroom_id: WORKROOM,
      room_seq: 2,
      state_version: 2,
      redaction_version: 1,
      driver: { driver_user_id: USER, driver_revision: 1, execution_mode: "gdd", mode_generation: 1 },
      worktree_claim: null,
      active_runs: [],
      active_turns: [],
      gdd_stage: null,
      plan: [],
      diff: null,
      pending_approvals: [],
      latest_switch: null,
    };
    server.push(join, "room:state_updated", update);
    const pull = await until(() => findPullEvents(0));
    expect(connection.channel.redactionVersion).toBe(0);
    expect(connection.channel.phase).toBe("joining");
    server.reply(pull, "ok", snapshot(2, { redaction_version: 1, recent_events: [] }));
    await until(() => connection.channel.phase === "live" && connection.channel.redactionVersion === 1);
    expect(connection.channel.roomSeq).toBe(2);
  });

  it("sends Take Driver, Pause & Take Over, Switch Agent, and Redact over HTTP with pending until receipt", async () => {
    const { connection, states } = open({ taskId: TASK });
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(2));
    await until(() => states.at(-1) === "live");

    const resolvers: ((response: Response) => void)[] = [];
    const calls = mockFetch(() => {
      const { promise, resolve } = Promise.withResolvers<Response>();
      resolvers.push(resolve);
      return promise;
    });

    const takeId = connection.send("take_driver", { expected_driver_user_id: USER, expected_driver_revision: 1 });
    expect(connection.channel.commands.get(takeId)?.status).toBe("pending");
    await until(() => calls.length === 1);
    expect(calls[0]).toMatchObject({
      url: `/api/v2/tasks/${TASK}/driver`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: {
        task_id: TASK,
        expected_driver_user_id: USER,
        expected_driver_revision: 1,
        client_command_id: takeId,
      },
    });
    expect(connection.channel.driver?.driver_user_id).toBe(USER);
    resolvers[0]?.(
      jsonResponse({
        replayed: false,
        driver_revision: 2,
        mode_generation: 1,
        pausing: false,
        fenced_effects: [],
        abort_commands: [],
        event_seq: 3,
        event: driverChanged(3, 2),
      }),
    );
    await until(() => connection.channel.commands.get(takeId)?.status === "synced");
    expect(connection.channel.driver).toMatchObject({ driver_user_id: USER, driver_revision: 1 });
    server.push(join, "room:state_updated", {
      workroom_id: WORKROOM,
      room_seq: 2,
      state_version: 2,
      redaction_version: 0,
      driver: { user_id: USER2, revision: 2, execution_mode: "interactive", mode_generation: 1 },
      worktree_claim: null,
      active_runs: [],
      active_turns: [TURN],
      gdd_stage: null,
      plan: [],
      diff: null,
      pending_approvals: [],
      latest_switch: null,
    });
    await until(() => connection.channel.driver?.driver_user_id === USER2);

    const pauseId = connection.send("pause_takeover", { expected_driver_revision: 2, expected_mode_generation: 1 });
    expect(connection.channel.commands.get(pauseId)?.status).toBe("pending");
    await until(() => calls.length === 2);
    expect(calls[1]).toMatchObject({
      url: `/api/v2/tasks/${TASK}/pause-takeover`,
      body: {
        task_id: TASK,
        expected_driver_revision: 2,
        expected_mode_generation: 1,
        client_command_id: pauseId,
      },
    });
    resolvers[1]?.(
      jsonResponse({
        replayed: false,
        driver_revision: 3,
        mode_generation: 2,
        pausing: true,
        fenced_effects: [],
        abort_commands: [],
        event_seq: 4,
        event: null,
      }),
    );
    await until(() => connection.channel.commands.get(pauseId)?.status === "synced");

    const switchId = connection.send("switch_agent", {
      from_run_id: RUN,
      to_agent_profile: "omp",
      expected_driver_revision: 3,
    });
    expect(connection.channel.commands.get(switchId)?.status).toBe("pending");
    await until(() => calls.length === 3);
    expect(calls[2]).toMatchObject({
      url: `/api/v2/tasks/${TASK}/switch`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: {
        task_id: TASK,
        from_run_id: RUN,
        to_agent_profile: "omp",
        expected_driver_revision: 3,
        client_command_id: switchId,
      },
    });
    resolvers[2]?.(jsonResponse({ switch_id: SWITCH, state: "pending", event: null, replayed: false, approval_events: [] }, 202));
    await until(() => connection.channel.commands.get(switchId)?.status === "synced");
    expect(connection.channel.commands.get(switchId)?.switchId).toBe(SWITCH);

    const redactId = connection.send("redact_event", { seq: 2, reason: "pii" });
    expect(connection.channel.commands.get(redactId)?.status).toBe("pending");
    await until(() => calls.length === 4);
    expect(calls[3]).toMatchObject({
      url: `/api/v2/workrooms/${WORKROOM}/events/2/redact`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: { seq: 2, reason: "pii", client_command_id: redactId },
    });
    resolvers[3]?.(jsonResponse({ event: null, redaction_version: 1, replayed: false }));
    await until(() => connection.channel.commands.get(redactId)?.status === "synced");
    const pull = await until(() => findPullEvents(0));
    server.reply(pull, "ok", snapshot(2, { redaction_version: 1, recent_events: [] }));
    await until(() => connection.channel.phase === "live" && connection.channel.redactionVersion === 1);

    expect(server.commands.filter((message) => ["take_driver", "pause_takeover", "switch_agent", "redact_event"].includes(message[3]))).toEqual([]);
  });

  it("surfaces HTTP rejection and network ambiguity, retries under the original client_command_id, and keeps channel-only mutations on channel", async () => {
    const { connection, states } = open({ taskId: () => TASK });
    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", snapshot(2));
    await until(() => states.at(-1) === "live");

    let mode: "reject" | "fail" | "accept" = "reject";
    const calls = mockFetch(() => {
      if (mode === "reject") return jsonResponse({ error: "driver_revision_mismatch", retry: "after_refresh" }, 409);
      if (mode === "fail") return Promise.reject(new TypeError("network down"));
      return jsonResponse({
        replayed: false,
        driver_revision: 2,
        mode_generation: 1,
        pausing: false,
        fenced_effects: [],
        abort_commands: [],
        event_seq: 3,
        event: null,
      });
    });
    const rejected = connection.send("take_driver", { expected_driver_user_id: USER, expected_driver_revision: 1 });
    await until(() => connection.channel.commands.get(rejected)?.status === "rejected");
    expect(connection.channel.commands.get(rejected)?.reason).toBe("driver_revision_mismatch");
    expect(connection.channel.driver?.driver_revision).toBe(1);

    mode = "fail";
    const ambiguous = connection.send("take_driver", { expected_driver_user_id: USER, expected_driver_revision: 1 });
    await until(() => connection.channel.commands.get(ambiguous)?.status === "unknown");
    mode = "accept";
    connection.send("take_driver", { expected_driver_revision: 99 }, ambiguous);
    expect(connection.channel.commands.get(ambiguous)?.status).toBe("pending");
    await until(() => connection.channel.commands.get(ambiguous)?.status === "synced");
    expect(calls).toHaveLength(3);
    expect(calls[2]?.body).toEqual(calls[1]?.body);
    expect(calls[2]?.body).toMatchObject({ client_command_id: ambiguous, expected_driver_revision: 1 });

    const fetchCalls = calls.length;
    const msgId = connection.send("post_message", { body: "hi" });
    const msgPush = await until(() => server.commands.find((message) => message[3] === "post_message"));
    expect(msgPush[4]).toEqual({ body: "hi", client_msg_id: msgId });
    server.reply(msgPush, "ok", { seq: 3, replayed: false });
    await until(() => connection.channel.commands.get(msgId)?.status === "synced");

    const planId = connection.send("update_plan_item", { item_key: "k1", state: "done" });
    const planPush = await until(() => server.commands.find((message) => message[3] === "update_plan_item"));
    expect(planPush[4]).toEqual({ item_key: "k1", state: "done", client_command_id: planId });
    server.reply(planPush, "ok", {
      replayed: false,
      event_seq: 4,
      plan: [{ item_key: "k1", title: "Step k1", state: "done", ordinal: 0 }],
    });
    await until(() => connection.channel.commands.get(planId)?.status === "synced");

    const approvalId = connection.send("approve_tool", { approval_request_id: APPROVAL, decision: "approved" });
    const approvalPush = await until(() => server.commands.find((message) => message[3] === "approve_tool"));
    expect(approvalPush[4]).toEqual({ approval_request_id: APPROVAL, decision: "approved", client_command_id: approvalId });
    server.reply(approvalPush, "ok", { replayed: false, approval_id: APPROVAL, status: "approved" });
    await until(() => connection.channel.commands.get(approvalId)?.status === "synced");
    expect(calls.length).toBe(fetchCalls);

    const badId = connection.send("post_message", { body: "bad reply" });
    const badPush = await until(() => server.commands.filter((message) => message[3] === "post_message")[1]);
    server.reply(badPush, "ok", { seq: "not-a-number" });
    await until(() => connection.channel.commands.get(badId)?.status === "unknown");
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
      return connectWorkroom(WORKROOM, {
        fetchGrant: () => Promise.resolve(grants[calls++] ?? null),
        socketOptions: { transport: FakeTransport, reconnectAfterMs: () => 50, rejoinAfterMs: () => 50, timeout: 150 },
      });
    });
    cleanups.push(connection.dispose);
    const firstJoin = await until(() => server.joins[0]);
    expect(calls).toBe(1);
    expect(server.transports[0]?.endpoint).toContain("token=sym_ws_first_grant_payload.0123456789abcdef");
    server.reply(firstJoin, "ok", snapshot(1));
    await until(() => connection.channel.phase === "live");

    server.current.drop();
    const secondJoin = await until(() => server.joins[1]);
    expect(calls).toBeGreaterThanOrEqual(2);
    expect(server.transports.at(-1)?.endpoint).toContain("token=sym_ws_second_grant_payload.0123456789abcdef");
    server.reply(secondJoin, "ok", delta(1));
    await until(() => connection.channel.phase === "live");
  });
});
