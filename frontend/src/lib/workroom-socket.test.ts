import { PROTOCOL_VERSION } from "@symmetry/contracts/browser";
import { createRoot, flush } from "solid-js";
import { beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { LiveWorkroom } from "./live-workroom.ts";
import { connectWorkroom, createPortalSocket, REJOIN_BACKOFF_MS, type ConnectWorkroomOptions } from "./workroom-socket.ts";
import { stubBrowserGlobals } from "../test-support/browser-globals.ts";
import { fakePhoenix, type FakePhoenix, type PhoenixMessage } from "../test-support/fake-phoenix.ts";
import { json, stubFetch } from "../test-support/http.ts";
import { contract, message, messages, TASK_ID, uuid, WORKROOM_ID, wireDelta, wireSnapshot } from "../test-support/wire.ts";

const NOW = Date.parse("2026-12-10T10:00:00Z");
const grant = (token: string, ttlMs = 3_600_000) => ({ token, expires_at: new Date(Date.now() + ttlMs).toISOString() });

let server: FakePhoenix;

beforeEach(() => {
  vi.useFakeTimers({ now: NOW });
  stubBrowserGlobals();
  server = fakePhoenix();
});

/** Runs the microtasks the fake server answers on, without moving the clock. */
const settle = () => vi.advanceTimersByTimeAsync(0);
const advance = (ms: number) => vi.advanceTimersByTimeAsync(ms);
const joins = () => server.received.filter((sent) => sent.event === "phx_join");

/** `connectWorkroom` under an owner, as the route component calls it; both end with the test. */
function ownedRoom(options: ConnectWorkroomOptions): LiveWorkroom {
  return createRoot((dispose) => {
    const room = connectWorkroom(WORKROOM_ID, options);
    onTestFinished(() => {
      room.dispose();
      dispose();
    });
    return room;
  });
}

function connect(options: ConnectWorkroomOptions = {}): LiveWorkroom {
  const socket = createPortalSocket({ transport: server.transport });
  socket.connect();
  onTestFinished(() => socket.disconnect());
  return ownedRoom({ socket, taskId: () => TASK_ID, ...options });
}

/** The join after the initial one, which the test has already taken. */
const nextRejoin = () => server.next("phx_join");

async function reply(to: PhoenixMessage, response: unknown, status: "ok" | "error" = "ok"): Promise<void> {
  server.reply(to, status, response);
  await settle();
}

async function connectLive(): Promise<{ room: LiveWorkroom; join: PhoenixMessage }> {
  const room = connect();
  const join = await server.next("phx_join");
  await reply(join, wireSnapshot({ roomSeq: 3 }));
  expect(room.state()).toBe("live");
  return { room, join };
}

describe("join and rejoin", () => {
  it("joins with the protocol version and the room's watermarks", async () => {
    const { join } = await connectLive();
    expect(join.topic).toBe(`workroom:${WORKROOM_ID}`);
    expect(join.payload).toEqual({ protocol_version: PROTOCOL_VERSION, after_seq: 0, redaction_version: 0 });
  });

  it.each<[string, (join: PhoenixMessage) => void]>([
    ["the connection drops", () => server.drop()],
    ["the server closes the channel", (join) => server.push(join, "phx_close", {})],
    ["the channel errors", (join) => server.push(join, "phx_error", {})],
  ])("goes offline and rejoins exactly once from the watermark when %s", async (_name, lose) => {
    const { room, join } = await connectLive();
    lose(join);
    await settle();
    expect(room.state()).toBe("offline");
    // Long enough for Phoenix's own rejoin of the abandoned channel, short of the join timeout.
    await advance(9_000);
    expect(joins().map((sent) => sent.payload["after_seq"])).toEqual([0, 3]);
    await reply(await nextRejoin(), wireDelta({ roomSeq: 3, stateVersion: 2 }));
    await advance(60_000);
    expect(joins()).toHaveLength(2);
    expect(room.state()).toBe("live");
  });

  it.each<[string, "ok" | "error", unknown]>([
    ["is rejected", "error", { error: "forbidden", retry: "never" }],
    ["does not decode", "ok", { mode: "snapshot" }],
  ])("rejoins after backoff, applying nothing, when the join reply %s", async (_name, status, response) => {
    const room = connect();
    await reply(await server.next("phx_join"), response, status);
    expect(room.state()).toBe("offline");
    expect(room.view.keys()).toEqual([]);
    await advance(REJOIN_BACKOFF_MS[0]);
    expect(joins()).toHaveLength(2);
  });

  it("backs off further on each failure and starts over once live", async () => {
    connect();
    let join = await server.next("phx_join");
    for (const delay of [...REJOIN_BACKOFF_MS, REJOIN_BACKOFF_MS[4]]) {
      await reply(join, {}, "error");
      const before = joins().length;
      await advance(delay - 1);
      expect(joins()).toHaveLength(before);
      await advance(1);
      join = await server.next("phx_join");
    }
    await reply(join, wireSnapshot({ roomSeq: 3 }));
    server.push(join, "phx_error", {});
    await advance(REJOIN_BACKOFF_MS[0]);
    expect(joins().at(-1)).not.toBe(join);
  });

  it("does not start the backoff over for a join that never reached live", async () => {
    connect();
    await reply(await server.next("phx_join"), {}, "error");
    await advance(REJOIN_BACKOFF_MS[0]);
    await reply(await server.next("phx_join"), wireSnapshot({ roomSeq: 3 }));
    server.drop();
    await advance(REJOIN_BACKOFF_MS[0]);
    // Live reset the backoff; this delta forces a snapshot pull, so the room is not live when the pull fails.
    await reply(await server.next("phx_join"), wireDelta({ roomSeq: 5, stateVersion: 2, events: [message(5)] }));
    await reply(await server.next("pull_events"), {}, "error");
    await advance(REJOIN_BACKOFF_MS[1] - 1);
    expect(joins()).toHaveLength(3);
    await advance(1);
    expect(joins()).toHaveLength(4);
  });
});

describe("channel pushes and snapshot pulls", () => {
  it("decodes each push before it reaches the room", async () => {
    const { room, join } = await connectLive();
    server.push(join, "room:event", message(4));
    server.push(join, "run:turn_started", { run_id: uuid(5), turn_id: "t", room_seq: 4, state_version: 2, redaction_version: 0 });
    server.push(join, "run:token_delta", { run_id: uuid(5), turn_id: "t", chunk_seq: 1, text: "typing" });
    await settle();
    expect(room.diagnostics()).toMatchObject({ roomSeq: 4, streamBufferChars: 6 });
    server.push(join, "run:turn_ended", { run_id: uuid(5), turn_id: "t", outcome: "completed" });
    await settle();
    expect(room.diagnostics().streamBufferChars).toBe(0);
  });

  it("replaces the room with one pull_events snapshot after an invalid push", async () => {
    const { room, join } = await connectLive();
    server.push(join, "room:event", { seq: 4 });
    const pull = await server.next("pull_events");
    expect(pull.payload).toEqual({ after_seq: 0 });
    expect(room.view.keys()).toEqual([]);
    await reply(pull, wireSnapshot({ roomSeq: 4 }));
    expect(room.view.keys()).toHaveLength(4);
    expect(server.received.filter((sent) => sent.event === "pull_events")).toHaveLength(1);
  });

  it.each<[string, "ok" | "error" | "timeout", unknown]>([
    ["is not a snapshot", "ok", wireDelta({ roomSeq: 3, stateVersion: 2 })],
    ["does not decode", "ok", {}],
    ["is rejected", "error", {}],
    ["never arrives", "timeout", undefined],
  ])("counts a pull reply that %s as a lost connection", async (_name, status, response) => {
    const { room, join } = await connectLive();
    server.push(join, "room:state_updated", {});
    const pull = await server.next("pull_events");
    if (status === "timeout") await advance(10_000);
    else await reply(pull, response, status);
    expect(room.view.keys()).toEqual([]);
    await advance(REJOIN_BACKOFF_MS[0]);
    expect(joins().at(-1)?.payload).toMatchObject({ after_seq: 0 });
  });

  it.each(["phx_join", "pull_events"])("ignores a %s reply that arrives after its attempt was abandoned", async (event) => {
    const room = connect();
    let pending = await server.next("phx_join");
    if (event === "pull_events") {
      await reply(pending, wireSnapshot({ roomSeq: 3 }));
      server.push(pending, "room:event", {});
      pending = await server.next("pull_events");
    }
    server.drop();
    await settle();
    await reply(pending, wireSnapshot({ roomSeq: 9 }));
    expect(room.state()).toBe("offline");
    expect(room.view.keys()).toEqual([]);
  });
});

describe("commands and history", () => {
  it("pushes on the joined channel and settles from its reply", async () => {
    const { room } = await connectLive();
    const id = room.commands.postMessage("hello");
    const push = await server.next("post_message");
    await reply(push, contract("workroom-mutation-ack", { seq: 4, client_msg_id: id, replayed: false }));
    expect(room.commands.command(id)).toMatchObject({ status: "synced", seq: 4 });
  });

  it("leaves a push unknown when no reply arrives", async () => {
    const { room } = await connectLive();
    const id = room.commands.postMessage("hello");
    await advance(10_000);
    expect(room.commands.command(id)?.status).toBe("unknown");
  });

  it("leaves a push unknown when no channel is joined", async () => {
    const room = connect();
    await server.next("phx_join");
    server.drop();
    await settle();
    const id = room.commands.postMessage("hello");
    flush();
    expect(room.commands.command(id)?.status).toBe("unknown");
  });

  it("reads history from just before the range up to its end", async () => {
    const http = stubFetch({
      [`GET /api/v2/workrooms/${WORKROOM_ID}/events`]: contract("workroom-events-page", {
        workroom_id: WORKROOM_ID,
        redaction_version: 0,
        cut_seq: 300,
        events: messages(101, 200),
      }),
    });
    const room = connect();
    await reply(await server.next("phx_join"), wireSnapshot({ roomSeq: 300 }));
    await expect(room.page("older")).resolves.toBe(true);
    expect(http.calls[0]?.url).toBe(`/api/v2/workrooms/${WORKROOM_ID}/events?after_seq=100&to_seq=200&limit=100`);
    http.on(`GET /api/v2/workrooms/${WORKROOM_ID}/events`, () => json({}, 500));
    await expect(room.page("older")).resolves.toBe(false);
  });
});

/** An HTTP reply that never arrives. */
const held = (): Promise<Response> => new Promise(() => undefined);

describe("dispose", () => {
  it("aborts in-flight requests, whose outcome then changes nothing", async () => {
    const http = stubFetch({
      [`GET /api/v2/workrooms/${WORKROOM_ID}/events`]: held,
      [`POST /api/v2/workrooms/${WORKROOM_ID}/events/2/redact`]: held,
    });
    const room = connect();
    await reply(await server.next("phx_join"), wireSnapshot({ roomSeq: 300 }));
    const paging = room.page("older");
    room.commands.redactEvent(2);
    room.dispose();
    await settle();
    expect(http.calls.map((call) => call.signal?.aborted)).toEqual([true, true]);
    await expect(paging).resolves.toBe(false);
    expect(room.commands.latest("redact_event")?.status).toBe("pending");
  });

  it.each([
    ["while live", false],
    ["with a rejoin pending", true],
  ])("never joins again after dispose %s, although the socket reconnects", async (_name, dropFirst) => {
    const { room } = await connectLive();
    if (dropFirst) server.drop();
    await settle();
    room.dispose();
    if (!dropFirst) server.drop();
    await advance(60_000);
    expect(server.connections.length).toBeGreaterThan(1);
    expect(joins()).toHaveLength(1);
  });
});

describe("websocket grant", () => {
  it("connects only with a fetched grant and refreshes an expired one before reconnecting", async () => {
    server.install();
    const grants = [grant("first", 60_000), grant("second", 3_600_000)];
    const fetchGrant = vi.fn(() => Promise.resolve(grants.shift() ?? null));
    const room = ownedRoom({ fetchGrant, socketOptions: { transport: server.transport } });
    expect(room.state()).toBe("connecting");
    expect(server.connections).toEqual([]);
    await reply(await server.next("phx_join"), wireSnapshot({ roomSeq: 3 }));
    expect(server.connections[0]).toContain("token=first");

    vi.setSystemTime(NOW + 120_000);
    server.drop();
    await advance(5_000);
    expect(fetchGrant).toHaveBeenCalledTimes(2);
    expect(server.connections.at(-1)).toContain("token=second");
    await reply(await nextRejoin(), wireDelta({ roomSeq: 3, stateVersion: 2 }));
    expect(room.state()).toBe("live");
  });

  it("retries after backoff while no grant can be fetched", async () => {
    const fetchGrant = vi.fn(() => Promise.resolve(null));
    const room = ownedRoom({ fetchGrant, socketOptions: { transport: server.transport } });
    await settle();
    expect(room.state()).toBe("offline");
    await advance(REJOIN_BACKOFF_MS[0]);
    expect(fetchGrant).toHaveBeenCalledTimes(2);
    expect(server.connections).toEqual([]);
  });
});
