import type { JSX } from "@solidjs/web";
import { cleanup, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createRouter, memoryHistory, useLocation } from "@solidjs/router";
import axe from "axe-core";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "../styles/app.css";
import { setCsrfToken } from "../lib/api.ts";
import { fetchInbox } from "../lib/portal-api.ts";
import { disconnectSharedPortalSocket, sharedPortalSocket } from "../lib/workroom-socket.ts";
import { FIXTURE_USER } from "../workroom/fixture-workroom.tsx";
import { AppShell } from "./app-shell.tsx";
import { SessionGate } from "./session.tsx";

const CSRF = "c".repeat(43);

async function settle(ms = 80): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

async function waitForPopoverClosed(): Promise<void> {
  await waitFor(() => {
    expect(screen.queryByRole("button", { name: "Sign out" })).toBeNull();
  });
}

async function clickCommandPaletteSignOut(): Promise<void> {
  await userEvent.keyboard("{Control>}k{/Control}");
  const palette = await screen.findByRole("dialog", { name: "Command palette" });
  await userEvent.click(within(palette).getByText("Sign out"));
  await waitFor(() => {
    expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();
  });
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), { status, headers: { "content-type": "application/json" } });
}

function authSessionPayload(groupRevalidationRequired?: boolean): Record<string, unknown> {
  return {
    schema_version: "symmetry.v2.auth_session",
    expires_at: "2026-12-12T00:00:00Z",
    csrf_token: CSRF,
    ...(groupRevalidationRequired === undefined ? {} : { group_revalidation_required: groupRevalidationRequired }),
    user: FIXTURE_USER,
  };
}

afterEach(() => {
  cleanup();
  setCsrfToken(null);
  disconnectSharedPortalSocket();
  localStorage.clear();
  vi.restoreAllMocks();
});

function mountGate(initialPath: string): { readonly pathname: () => string; readonly search: () => string } {
  let currentPathname = initialPath;
  let currentSearch = "";
  const LoginSpy = (): JSX.Element => {
    const loc = useLocation();
    currentPathname = loc.pathname;
    currentSearch = loc.search;
    return <div data-testid="login-screen">Login Screen</div>;
  };
  const Router = createRouter({
    history: memoryHistory(initialPath),
    base: "/portal",
    routes: [
      { path: "/login", component: LoginSpy },
      {
        path: "*rest",
        component: () => (
          <SessionGate>
            {(user) => {
              const loc = useLocation();
              currentPathname = loc.pathname;
              currentSearch = loc.search;
              return <div data-testid="authed-shell">Signed in as {user.display_name}</div>;
            }}
          </SessionGate>
        ),
      },
    ],
  });
  render(() => <Router>{(r) => r.children}</Router>);
  return { pathname: () => currentPathname, search: () => currentSearch };
}

describe("SessionGate group revalidation", () => {
  it("stays mounted when group_revalidation_required is false", async () => {
    vi.spyOn(window, "fetch").mockResolvedValue(jsonResponse(authSessionPayload(false)));
    const route = mountGate("/portal/workrooms");
    await settle();
    expect(screen.getByTestId("authed-shell").textContent).toContain(FIXTURE_USER.display_name);
    expect(route.pathname()).toBe("/portal/workrooms");
  });

  it("redirects to /portal/login when /portal/api/session returns group_revalidation_required: true", async () => {
    vi.spyOn(window, "fetch").mockResolvedValue(jsonResponse(authSessionPayload(true)));
    const route = mountGate("/portal/sessions?q=auth&scope=turns");
    await settle();
    expect(screen.getByTestId("login-screen")).not.toBeNull();
    expect(route.pathname()).toBe("/portal/login");
    expect(route.search()).toBe("?return_to=%2Fportal%2Fsessions%3Fq%3Dauth%26scope%3Dturns");
  });

  it("redirects to /portal/login when /portal/api/session rejects with HTTP 403 group_revalidation_required", async () => {
    vi.spyOn(window, "fetch").mockResolvedValue(jsonResponse({ error: "group_revalidation_required" }, 403));
    const route = mountGate("/portal/inbox");
    await settle();
    expect(screen.getByTestId("login-screen")).not.toBeNull();
    expect(route.pathname()).toBe("/portal/login");
    expect(route.search()).toBe("?return_to=%2Fportal%2Finbox");
  });

  it("redirects an already-mounted shell when a later privileged API call returns 403 group_revalidation_required", async () => {
    vi.spyOn(window, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url === "/portal/api/session") return Promise.resolve(jsonResponse(authSessionPayload(false)));
      return Promise.resolve(jsonResponse({ error: "group_revalidation_required" }, 403));
    });
    const route = mountGate("/portal/projects");
    await settle();
    expect(screen.getByTestId("authed-shell")).not.toBeNull();

    await fetchInbox();
    await settle();
    expect(screen.getByTestId("login-screen")).not.toBeNull();
    expect(route.pathname()).toBe("/portal/login");
    expect(route.search()).toBe("?return_to=%2Fportal%2Fprojects");
  });
});

describe("Portal sign-out UI controls", () => {
  it("guards re-entry across LeftRail and CommandPalette and surfaces failed sign-out inline", async () => {
    const pending = Promise.withResolvers<{ readonly ok: true; readonly data: undefined } | { readonly ok: false; readonly error: { readonly kind: "http"; readonly status: number; readonly body: unknown; readonly retry: "after_refresh" | "backoff" | "never" | "reconcile" | null } }>();
    const onLogout = vi
      .fn<() => Promise<{ readonly ok: true; readonly data: undefined } | { readonly ok: false; readonly error: { readonly kind: "http"; readonly status: number; readonly body: unknown; readonly retry: "after_refresh" | "backoff" | "never" | "reconcile" | null } }>>()
      .mockReturnValueOnce(pending.promise)
      .mockResolvedValueOnce({ ok: true, data: undefined });
    const Router = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => <AppShell user={FIXTURE_USER} onlineCount={2} inboxCount={0} workrooms={[]} onLogout={onLogout} />,
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle();

    const accountTrigger = screen.getByRole("button", { name: new RegExp(`${FIXTURE_USER.display_name}.*account menu`) });

    await userEvent.click(accountTrigger);
    const signOutButton = await screen.findByRole("button", { name: "Sign out" });
    await userEvent.click(signOutButton);
    await waitForPopoverClosed();
    expect(onLogout).toHaveBeenCalledTimes(1);

    await userEvent.click(accountTrigger);
    expect((await screen.findByRole("button", { name: "Sign out" })).hasAttribute("disabled")).toBe(true);
    await userEvent.keyboard("{Escape}");
    await waitForPopoverClosed();

    await clickCommandPaletteSignOut();
    expect(onLogout).toHaveBeenCalledTimes(1);

    pending.resolve({ ok: false, error: { kind: "http", status: 502, body: { error: "bad_gateway" }, retry: "backoff" } });
    expect((await screen.findByRole("alert")).textContent).toContain("Sign-out failed");

    await userEvent.click(accountTrigger);
    expect((await screen.findByRole("button", { name: "Sign out" })).hasAttribute("disabled")).toBe(false);
    await userEvent.keyboard("{Escape}");
    await waitForPopoverClosed();

    await clickCommandPaletteSignOut();
    expect(onLogout).toHaveBeenCalledTimes(2);

    await userEvent.click(accountTrigger);
    expect((await screen.findByRole("button", { name: "Sign out" })).hasAttribute("disabled")).toBe(true);
  });

  it.each(["dark", "light"] as const)("keeps sign-out failure alert visible and accessible when the navigation rail is collapsed (%s)", async (theme) => {
    document.documentElement.dataset["theme"] = theme;
    const onLogout = vi
      .fn<() => Promise<{ readonly ok: false; readonly error: { readonly kind: "network" } }>>()
      .mockResolvedValue({ ok: false, error: { kind: "network" } });
    const Router = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={2} inboxCount={0} workrooms={[]} onLogout={onLogout}>
              <main class="flex-1 p-lg">
                <h1>Inbox</h1>
              </main>
            </AppShell>
          ),
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle();

    await userEvent.click(screen.getByRole("button", { name: "Collapse navigation rail" }));
    await settle();
    expect(screen.getByRole("button", { name: "Expand navigation rail" }).getAttribute("aria-expanded")).toBe("false");

    await userEvent.click(screen.getByRole("button", { name: new RegExp(`${FIXTURE_USER.display_name}.*account menu`) }));
    await settle();
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    await settle();

    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Control is unreachable.");
    expect(alert.getBoundingClientRect().width).toBeGreaterThan(0);
    expect(alert.getBoundingClientRect().height).toBeGreaterThan(0);

    const audit = await axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] } });
    const serious = audit.violations.filter((v) => v.impact === "serious" || v.impact === "critical");
    expect(serious).toEqual([]);

    await userEvent.click(screen.getByRole("button", { name: "Dismiss sign-out error" }));
    await settle();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("keeps a full display name like Alice Example untruncated in the 224px Left Rail footer", async () => {
    document.documentElement.dataset["theme"] = "dark";
    const aliceUser = { id: "u-alice-example", display_name: "Alice Example" };
    const Router = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={aliceUser} onlineCount={4} inboxCount={2} workrooms={[]}>
              <main class="flex-1 p-lg">
                <h1>Inbox</h1>
              </main>
            </AppShell>
          ),
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle();

    const nameEl = screen.getByText("Alice Example");
    expect(nameEl.clientWidth).toBeGreaterThan(0);
    expect(nameEl.scrollWidth).toBeLessThanOrEqual(nameEl.clientWidth + 1);
  });
});

function presenceMeta(id: string): { metas: { phx_ref: string }[] } {
  return { metas: [{ phx_ref: `ref-${id}` }] };
}

function makeMockChannel(leaveFn: () => void, handlers: Map<string, (payload: unknown) => void>) {
  const joinPush = { receive: () => joinPush };
  return {
    on: (event: string, cb: (payload: unknown) => void) => {
      handlers.set(event, cb);
      return 1;
    },
    onError: vi.fn(),
    onClose: vi.fn(),
    join: vi.fn(() => joinPush),
    leave: leaveFn,
    state: "joined",
    joinRef: () => "1",
  };
}

describe("AppShell live fleet presence and navigation summary refresh", () => {
  it("updates online count from live fleet presence, refreshes inbox/workrooms on focus/route change, and disposes cleanly on unmount", async () => {
    const managed = sharedPortalSocket();
    const handlers = new Map<string, (payload: unknown) => void>();
    let errorHandler: (() => void) | null = null;
    const joinPush = {
      receive: () => joinPush,
    };
    const leave = vi.fn();
    const fakeChannel = {
      on: (event: string, cb: (payload: unknown) => void) => {
        handlers.set(event, cb);
        return 1;
      },
      onError: vi.fn((cb: () => void) => {
        errorHandler = cb;
      }),
      onClose: vi.fn(),
      join: vi.fn(() => joinPush),
      leave,
      state: "joined",
      joinRef: () => "1",
    };
    vi.spyOn(managed.socket, "isConnected").mockReturnValue(true);
    const channelSpy = vi.spyOn(managed.socket, "channel").mockReturnValue(fakeChannel as never);

    let inboxTotal = 1;
    let fleetOnlineCount = 1;
    let boardCalls = 0;
    let inboxCalls = 0;
    vi.spyOn(window, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.startsWith("/portal/api/fleet")) {
        return Promise.resolve(
          jsonResponse({
            team_id: "team-live-1",
            instances: Array.from({ length: fleetOnlineCount }, (_, index) => ({
              instance_id: `inst-${String(index + 1)}`,
              owner_user_id: FIXTURE_USER.id,
              member_name: "Han",
              instance_kind: "workstation",
              hostname: `han-dev-${String(index + 1)}`,
              os: "linux",
              arch: "amd64",
              status: "active",
              online: true,
              bundle_revision_id: null,
              bundle_revision: null,
              manifest_sha256: null,
              drift_count: 0,
              drift: {},
              provenance: [],
              harnesses: [],
              reported_at: null,
            })),
            revisions: [],
            current_bundle: null,
            pending_approvals: [],
            merge_proposals: [],
          }),
        );
      }
      if (url.startsWith("/portal/api/inbox")) {
        inboxCalls += 1;
        return Promise.resolve(
          jsonResponse({
            items: [],
            counts: { total: inboxTotal, approvals: 0, attention: 0, relays: 0, conflicts: 0, threads: 0 },
            user_id: FIXTURE_USER.id,
          }),
        );
      }
      if (url.startsWith("/portal/api/board")) {
        boardCalls += 1;
        return Promise.resolve(
          jsonResponse({
            projects: [],
            tasks: [],
            workrooms: [
              {
                id: `wr-${String(boardCalls)}`,
                task_id: `task-${String(boardCalls)}`,
                reference: `SYM-${String(boardCalls)}`,
                title: `Workroom ${String(boardCalls)}`,
                harness: "CX",
                execution_mode: "interactive",
                room_seq: boardCalls,
                state: "idle",
                updated_at: "2026-12-11T10:00:00Z",
              },
            ],
          }),
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const Router = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => (
            <AppShell user={FIXTURE_USER} hydrate>
              {p.children}
            </AppShell>
          ),
          children: [
            { path: "/inbox", component: () => <div>Inbox</div> },
            { path: "/projects", component: () => <div>Projects</div> },
          ],
        },
      ],
    });
    const view = render(() => <Router>{(r) => r.children}</Router>);
    await settle(100);

    expect(channelSpy).toHaveBeenCalledTimes(1);
    expect(channelSpy).toHaveBeenCalledWith("fleet:team-live-1", { protocol_version: "2.0.0" });
    expect(document.body.textContent).toContain("Core · 1 online");

    const onPresenceState = handlers.get("presence_state");
    const onPresenceDiff = handlers.get("presence_diff");
    expect(onPresenceState).toBeDefined();
    expect(onPresenceDiff).toBeDefined();
    onPresenceState?.({ "inst-1": presenceMeta("1"), "inst-2": presenceMeta("2"), "inst-3": presenceMeta("3") });
    await settle(40);
    expect(document.body.textContent).toContain("Core · 3 online");

    onPresenceDiff?.({ joins: {}, leaves: { "inst-2": presenceMeta("2"), "inst-3": presenceMeta("3") } });
    await settle(40);
    expect(document.body.textContent).toContain("Core · 1 online");

    inboxTotal = 5;
    fleetOnlineCount = 4;
    window.dispatchEvent(new Event("focus"));
    window.dispatchEvent(new Event("focus"));
    await settle(350);
    expect(inboxCalls).toBe(2);
    expect(boardCalls).toBe(2);
    expect(document.body.textContent).toContain("SYM-2 · Workroom 2");
    expect(screen.getByRole("link", { name: /^Inbox\s*5$/ })).not.toBeNull();
    expect(document.body.textContent).toContain("Core · 1 online");

    (errorHandler as (() => void) | null)?.();
    await settle(40);
    expect(document.body.textContent).toContain("Core · 4 online");

    onPresenceState?.({ "inst-1": presenceMeta("1"), "inst-2": presenceMeta("2") });
    await settle(40);
    expect(document.body.textContent).toContain("Core · 2 online");

    // The disconnected presence status schedules its own debounced refresh. Let it settle so the
    // route assertion measures exactly one navigation refresh, never a slow click racing that timer.
    await settle(350);
    const inboxBeforeRoute = inboxCalls;
    inboxTotal = 7;
    await userEvent.click(screen.getByRole("link", { name: "Projects & Tasks" }));
    await settle(350);
    expect(channelSpy).toHaveBeenCalledTimes(1);
    expect(inboxCalls).toBe(inboxBeforeRoute + 1);
    expect(document.body.textContent).toContain(`SYM-${String(boardCalls)} · Workroom ${String(boardCalls)}`);
    expect(screen.getByRole("link", { name: /^Inbox\s*7$/ })).not.toBeNull();

    view.unmount();
    expect(leave).toHaveBeenCalledTimes(1);
  });

  it("retries disconnected fleet presence on window focus after initial ws-grant failure", async () => {
    const managed = sharedPortalSocket();
    const firstLeave = vi.fn();
    const secondLeave = vi.fn();
    const secondHandlers = new Map<string, (payload: unknown) => void>();
    const firstChannel = makeMockChannel(firstLeave, new Map());
    const secondChannel = makeMockChannel(secondLeave, secondHandlers);
    vi.spyOn(managed.socket, "isConnected").mockReturnValue(false);
    const ensureSpy = vi.spyOn(managed, "ensureConnected").mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const channelSpy = vi
      .spyOn(managed.socket, "channel")
      .mockReturnValueOnce(firstChannel as never)
      .mockReturnValueOnce(secondChannel as never);

    vi.spyOn(window, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.startsWith("/portal/api/fleet")) {
        return Promise.resolve(
          jsonResponse({
            team_id: "team-retry-1",
            instances: [],
            revisions: [],
            current_bundle: null,
            pending_approvals: [],
            merge_proposals: [],
          }),
        );
      }
      if (url.startsWith("/portal/api/inbox")) {
        return Promise.resolve(
          jsonResponse({
            items: [],
            counts: { total: 0, approvals: 0, attention: 0, relays: 0, conflicts: 0, threads: 0 },
            user_id: FIXTURE_USER.id,
          }),
        );
      }
      return Promise.resolve(jsonResponse({ projects: [], tasks: [], workrooms: [] }));
    });

    const Router = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => <AppShell user={FIXTURE_USER} hydrate />,
        },
      ],
    });
    const view = render(() => <Router>{(r) => r.children}</Router>);
    await settle(100);

    expect(ensureSpy).toHaveBeenCalledTimes(1);
    expect(firstLeave).toHaveBeenCalledTimes(1);
    expect(document.body.textContent).toContain("Core · 0 online");

    window.dispatchEvent(new Event("focus"));
    await settle(100);

    expect(ensureSpy).toHaveBeenCalledTimes(2);
    expect(channelSpy).toHaveBeenCalledTimes(2);
    secondHandlers.get("presence_state")?.({ "inst-1": presenceMeta("1"), "inst-2": presenceMeta("2") });
    await settle(40);
    expect(document.body.textContent).toContain("Core · 2 online");

    view.unmount();
    expect(secondLeave).toHaveBeenCalledTimes(1);
  });
});
