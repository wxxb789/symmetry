import { Channel } from "phoenix";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { stubBrowserGlobals } from "../test-support/browser-globals.ts";
import { fakePhoenix, type FakePhoenix, type PhoenixMessage } from "../test-support/fake-phoenix.ts";
import { json, stubFetch, type FetchStub } from "../test-support/http.ts";
import { connectFleetPresence, type FleetPresenceStatus } from "./fleet-presence.ts";
import { disconnectSharedPortalSocket } from "./workroom-socket.ts";

const GRANT = { token: `sym_ws_${"a".repeat(32)}.${"b".repeat(32)}`, expires_at: "2999-01-01T00:00:00Z" };

/** One subscriber, recording what it is told; `told` resolves when a status arrives. */
function subscribe(teamId: string) {
  const statuses: FleetPresenceStatus[] = [];
  const online: string[][] = [];
  const waiting = new Map<FleetPresenceStatus, (value: null) => void>();
  const handle = connectFleetPresence(teamId, {
    onStatus: (status) => {
      statuses.push(status);
      waiting.get(status)?.(null);
    },
    onOnlineIds: (ids) => online.push([...ids].toSorted()),
  });
  const told = (status: FleetPresenceStatus): Promise<null> => {
    if (statuses.includes(status)) return Promise.resolve(null);
    const { promise, resolve } = Promise.withResolvers<null>();
    waiting.set(status, resolve);
    return promise;
  };
  return { handle, statuses, online, told };
}

const metas = (id: string) => ({ metas: [{ phx_ref: `ref-${id}` }] });

let server: FakePhoenix;
let http: FetchStub;
beforeEach(() => {
  stubBrowserGlobals();
  server = fakePhoenix();
  server.install();
  http = stubFetch({ "POST /portal/api/ws-grant": GRANT });
});

/** Accepts the join and syncs `ids` as present. */
function goLive(join: PhoenixMessage, ...ids: string[]): void {
  server.reply(join, "ok");
  server.push(join, "presence_state", Object.fromEntries(ids.map((id) => [id, metas(id)])));
}

describe("fleet presence", () => {
  it("abandons the topic when the socket cannot connect and joins afresh on the next subscribe", async () => {
    http.on("POST /portal/api/ws-grant", () => json({ error: "unauthorized" }, 401));
    const failed = subscribe("offline");
    await failed.told("disconnected");
    expect(failed.statuses).toEqual(["connecting", "disconnected"]);
    expect(server.received).toEqual([]);

    http.on("POST /portal/api/ws-grant", GRANT);
    const retry = subscribe("offline");
    const join = await server.next("phx_join");
    expect(join.topic).toBe("fleet:offline");
    server.reply(join, "ok");
    expect(retry.statuses).not.toContain("live");
    server.push(join, "presence_state", { a: metas("a"), b: metas("b") });
    expect(retry.statuses.at(-1)).toBe("live");
    expect(retry.online).toEqual([["a", "b"]]);
  });

  it("shares one channel per team, replays to late subscribers and leaves with the last one", async () => {
    const leave = vi.spyOn(Channel.prototype, "leave");
    const first = subscribe("shared");
    const join = await server.next("phx_join");
    goLive(join, "a");

    const late = subscribe("shared");
    expect(late.statuses).toEqual(["live"]);
    expect(late.online).toEqual([["a"]]);

    first.handle.dispose();
    first.handle.dispose();
    server.push(join, "presence_diff", { joins: { b: metas("b") }, leaves: {} });
    expect(first.online).toEqual([["a"]]);
    expect(late.online.at(-1)).toEqual(["a", "b"]);
    expect(leave).not.toHaveBeenCalled();

    late.handle.dispose();
    expect(leave).toHaveBeenCalledTimes(1);
    expect(server.received.filter((message) => message.event === "phx_join")).toHaveLength(1);
  });

  it("moves to a new channel when the shared socket is replaced, out of reach of stale handles", async () => {
    const leave = vi.spyOn(Channel.prototype, "leave");
    const stale = subscribe("replaced");
    goLive(await server.next("phx_join"), "a");
    disconnectSharedPortalSocket();

    const fresh = subscribe("replaced");
    expect(leave).toHaveBeenCalledTimes(1);
    const join = await server.next("phx_join");
    goLive(join, "b");
    expect(fresh.online).toEqual([["b"]]);

    stale.handle.dispose();
    expect(leave).toHaveBeenCalledTimes(1);
    fresh.handle.dispose();
    expect(leave).toHaveBeenCalledTimes(2);
  });
});
