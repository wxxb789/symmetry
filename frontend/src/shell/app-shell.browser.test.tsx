import { useNavigate, type Navigator } from "@solidjs/router";
import { describe, expect, it, vi } from "vitest";
import { page } from "vitest/browser";
import { PROTOCOL_VERSION } from "../lib/protocol.ts";
import { fakePhoenix, type PhoenixMessage } from "../test-support/fake-phoenix.ts";
import { json, stubFetch } from "../test-support/http.ts";
import { board, fleet, fleetInstance, inbox } from "../test-support/portal.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { USER, uuid } from "../test-support/wire.ts";
import { AppShell } from "./app-shell.tsx";

const TEAM = uuid(401);
const FLEET = fleet({ team_id: TEAM, instances: [fleetInstance({ online: true }), fleetInstance({ instance_id: uuid(402), online: false })] });
const GRANT = "POST /portal/api/ws-grant";
const grant = () => json({ token: `sym_ws_${"a".repeat(16)}.${"b".repeat(32)}`, expires_at: "2099-01-01T00:00:00Z" });

function mount(grantRoute: () => Response = grant) {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const server = fakePhoenix();
  server.install();
  const http = stubFetch({
    "GET /portal/api/board": board(),
    "GET /portal/api/inbox": inbox(),
    "GET /portal/api/fleet": FLEET,
    [GRANT]: grantRoute,
  });
  let navigate!: Navigator;
  const view = renderAtRoute("/portal/inbox", () => {
    navigate = useNavigate();
    return <AppShell user={USER} hydrate />;
  });
  const reads = (path: string): number => http.calls.filter((call) => call.url.startsWith(`/portal/api/${path}`)).length;
  return { server, http, view, reads, navigate: (to: string) => navigate(to) };
}

const online = async (count: number): Promise<void> => {
  await expect.element(page.getByText(`Core · ${String(count)} online`)).toBeVisible();
};
const presence = (...ids: string[]) => Object.fromEntries(ids.map((id) => [id, { metas: [{ phx_ref: id }] }]));
const join = async (server: ReturnType<typeof fakePhoenix>): Promise<PhoenixMessage> => {
  const message = await server.next("phx_join");
  server.reply(message, "ok");
  return message;
};

describe("fleet presence on the rail", () => {
  it("counts presence on one team channel, falls back on channel error, resumes, and leaves on unmount", async () => {
    const { server, view } = mount();
    const joined = await join(server);
    expect([joined.topic, joined.payload]).toEqual([`fleet:${TEAM}`, { protocol_version: PROTOCOL_VERSION }]);
    server.push(joined, "presence_state", presence("a", "b", "c"));
    await online(3);
    expect(server.received.filter((message) => message.event === "phx_join")).toHaveLength(1);

    server.push(joined, "phx_error", {});
    await online(1);
    await vi.advanceTimersByTimeAsync(10_000);
    const rejoined = await join(server);
    server.push(rejoined, "presence_state", presence("a", "b"));
    await online(2);

    const channelLeft = vi.spyOn(WebSocket.prototype, "send");
    view.unmount();
    expect(channelLeft.mock.calls.map(([frame]) => frame as string)).toEqual([expect.stringContaining(`"fleet:${TEAM}","phx_leave"`)]);
  });

  it("abandons the channel after a refused grant and retries on window focus", async () => {
    let attempts = 0;
    const { server, reads } = mount(() => ((attempts += 1) === 1 ? json({ error: "unavailable" }, 503) : grant()));
    await expect.poll(() => reads("ws-grant")).toBe(1);
    await online(1);
    expect(server.connections).toHaveLength(0);
    window.dispatchEvent(new Event("focus"));
    const joined = await join(server);
    server.push(joined, "presence_state", presence("a", "b"));
    await online(2);
  });
});

it("debounces a burst of focus events into one refresh, and a route change into one more, without rejoining", async () => {
  const { server, http, reads, navigate } = mount();
  const joined = await join(server);
  server.push(joined, "presence_state", presence("a"));
  await online(1);
  const counts = () => ["board", "inbox", "fleet"].map(reads);
  await vi.advanceTimersByTimeAsync(1_000);
  expect(counts()).toEqual([1, 1, 1]);

  http.on("GET /portal/api/inbox", { ...inbox(), counts: { total: 4, approvals: 0, attention: 0, relays: 0, conflicts: 0, threads: 4 } });
  http.on(
    "GET /portal/api/board",
    board({
      workrooms: [
        { id: uuid(5), task_id: null, reference: "SYM-9", title: "Fresh room", harness: "CX", execution_mode: "interactive", room_seq: 0, state: "idle", updated_at: null },
      ],
    }),
  );
  for (let i = 0; i < 3; i += 1) window.dispatchEvent(new Event("focus"));
  await vi.advanceTimersByTimeAsync(249);
  expect(counts()).toEqual([1, 1, 1]);
  await vi.advanceTimersByTimeAsync(1);
  expect(counts()).toEqual([2, 2, 2]);
  await expect.element(page.getByRole("link", { name: /Inbox 4/ })).toBeVisible();
  await expect.element(page.getByRole("link", { name: /SYM-9 · Fresh room/ })).toBeVisible();

  navigate("/portal/projects");
  await vi.advanceTimersByTimeAsync(1_000);
  expect(counts()).toEqual([3, 3, 3]);
  expect(server.received.filter((message) => message.event === "phx_join")).toHaveLength(1);
});
