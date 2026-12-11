import type { JSX } from "@solidjs/web";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { createRouter, memoryHistory, useLocation } from "@solidjs/router";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "../styles/app.css";
import { setCsrfToken } from "../lib/api.ts";
import { fetchInbox } from "../lib/portal-api.ts";
import { disconnectSharedPortalSocket, sharedPortalSocket } from "../lib/workroom-socket.ts";
import { FIXTURE_USER } from "../workroom/fixture-workroom.tsx";
import { AppShell } from "./app-shell.tsx";
import { CommandPalette } from "./command-palette.tsx";
import { LeftRail } from "./left-rail.tsx";
import { SessionGate } from "./session.tsx";
import { ShellContext, createShellState } from "./shell-state.ts";

const CSRF = "c".repeat(43);

async function settle(ms = 80): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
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
    const route = mountGate("/portal/workrooms");
    await settle();
    expect(screen.getByTestId("login-screen")).not.toBeNull();
    expect(route.pathname()).toBe("/portal/login");
    expect(route.search()).toBe("?return_to=%2Fportal%2Fworkrooms");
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
  it("invokes logout from LeftRail sign-out button and CommandPalette Sign out entry", async () => {
    const onLogout = vi.fn<() => Promise<void>>().mockResolvedValue(undefined);
    const Router = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => {
            const shell = createShellState();
            return (
              <ShellContext value={shell}>
                <LeftRail
                  userName={FIXTURE_USER.display_name}
                  onlineCount={2}
                  inboxCount={0}
                  workrooms={[]}
                  onLogout={onLogout}
                  paletteTrigger={<CommandPalette onLogout={onLogout} />}
                />
              </ShellContext>
            );
          },
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle();

    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    await settle();
    expect(onLogout).toHaveBeenCalledTimes(1);

    await userEvent.keyboard("{Control>}k{/Control}");
    await settle();
    await userEvent.click(screen.getByText("Sign out"));
    await settle();
    expect(onLogout).toHaveBeenCalledTimes(2);
  });
});

function presenceMeta(id: string): { metas: { phx_ref: string }[] } {
  return { metas: [{ phx_ref: `ref-${id}` }] };
}

describe("AppShell live fleet presence and navigation summary refresh", () => {
  it("updates online count from live fleet presence, refreshes inbox/workrooms on focus/route change, and disposes cleanly on unmount", async () => {
    const managed = sharedPortalSocket();
    const handlers = new Map<string, (payload: unknown) => void>();
    const joinPush = {
      receive: () => joinPush,
    };
    const leave = vi.fn();
    const fakeChannel = {
      on: (event: string, cb: (payload: unknown) => void) => {
        handlers.set(event, cb);
        return 1;
      },
      onError: vi.fn(),
      onClose: vi.fn(),
      join: vi.fn(() => joinPush),
      leave,
      state: "joined",
      joinRef: () => "1",
    };
    vi.spyOn(managed.socket, "isConnected").mockReturnValue(true);
    const channelSpy = vi.spyOn(managed.socket, "channel").mockReturnValue(fakeChannel as never);

    let inboxTotal = 1;
    let boardCalls = 0;
    let inboxCalls = 0;
    vi.spyOn(window, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.startsWith("/portal/api/fleet")) {
        return Promise.resolve(
          jsonResponse({
            team_id: "team-live-1",
            instances: [
              {
                instance_id: "inst-1",
                owner_user_id: FIXTURE_USER.id,
                member_name: "Han",
                instance_kind: "workstation",
                hostname: "han-dev",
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
              },
            ],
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
                execution_mode: "co_working",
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
    expect(channelSpy).toHaveBeenCalledWith("fleet:team-live-1", {});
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

    // Focus bursts debounce into a single refresh updating inbox badge + workrooms.
    inboxTotal = 5;
    window.dispatchEvent(new Event("focus"));
    window.dispatchEvent(new Event("focus"));
    await settle(350);
    expect(inboxCalls).toBe(2);
    expect(boardCalls).toBe(2);
    expect(document.body.textContent).toContain("SYM-2 · Workroom 2");
    expect(screen.getByRole("link", { name: /^Inbox\s*5$/ })).not.toBeNull();

    // Route change triggers a debounced refresh without duplicating presence subscriptions.
    inboxTotal = 7;
    await userEvent.click(screen.getByRole("link", { name: "Projects & Tasks" }));
    await settle(350);
    expect(channelSpy).toHaveBeenCalledTimes(1);
    expect(inboxCalls).toBe(3);
    expect(document.body.textContent).toContain("SYM-3 · Workroom 3");
    expect(screen.getByRole("link", { name: /^Inbox\s*7$/ })).not.toBeNull();

    view.unmount();
    expect(leave).toHaveBeenCalledTimes(1);
  });
});
