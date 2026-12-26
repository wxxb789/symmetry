import type { JSX } from "@solidjs/web";
import { createRouter, memoryHistory } from "@solidjs/router";
import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush, onSettled, Show } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "../styles/app.css";
import { WorkroomChannel, type ChannelHost } from "../lib/workroom-channel.ts";
import { createWorkroomView } from "../lib/workroom-store.ts";
import type { JoinSnapshot } from "../lib/wire-schemas.ts";
import type { OwnedInstanceSummary } from "../lib/portal-schemas.ts";
import { AppShell } from "../shell/app-shell.tsx";
import { BindWorktreeDialog } from "./dialogs.tsx";
import { FIXTURE_WORKROOM } from "./fixture-data.ts";
import { FIXTURE_USER } from "./fixture-workroom.tsx";
import type { WorkroomSource } from "./source.ts";
import { WorkroomPage } from "./workroom-page.tsx";

const TASK = "0193ad10-0000-7000-8000-0000000000bb";
const FIRST_INSTANCE = "0193ad13-0000-7000-8000-0000000000a1";
const SECOND_INSTANCE = "0193ad13-0000-7000-8000-0000000000a2";
const FIRST_WORKTREE = "0193ad13-0000-7000-8000-0000000000b1";
const SECOND_WORKTREE = "0193ad13-0000-7000-8000-0000000000b2";
const FIRST_LOCAL = "1".repeat(64);
const SECOND_LOCAL = "2".repeat(64);
const AT = "2026-12-10T10:00:00Z";

const OWNED_INSTANCES: readonly OwnedInstanceSummary[] = [
  {
    instance_id: FIRST_INSTANCE,
    hostname: "laptop-a",
    os: "linux",
    arch: "x64",
    worktrees: [
      { worktree_id: FIRST_WORKTREE, local_worktree_id: FIRST_LOCAL, display_path: "/srv/a", reported_at: AT },
    ],
  },
  {
    instance_id: SECOND_INSTANCE,
    hostname: "laptop-b",
    os: "linux",
    arch: "x64",
    worktrees: [
      { worktree_id: SECOND_WORKTREE, local_worktree_id: SECOND_LOCAL, display_path: "/srv/b", reported_at: AT },
    ],
  },
];

function settle(ms = 40): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  return promise;
}

async function until<T>(read: () => T | undefined | false, ms = 4000): Promise<T> {
  const deadline = performance.now() + ms;
  for (;;) {
    const value = read();
    if (value !== undefined && value !== false) return value;
    if (performance.now() > deadline) throw new Error("condition not reached");
    await settle(16);
  }
}

function requireElement<T>(element: T | null | undefined, label: string): T {
  if (element === null || element === undefined) throw new Error(`missing ${label}`);
  return element;
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), { status, headers: { "content-type": "application/json" } });
}

function snapshot(driverId: string): JoinSnapshot {
  return {
    mode: "snapshot",
    room_seq: 0,
    state_version: 1,
    redaction_version: 0,
    active_turns: [],
    driver: { driver_user_id: driverId, driver_revision: 4, execution_mode: "interactive", mode_generation: 2 },
    worktree_claim: null,
    contract_revision: null,
    plan: [],
    gdd_stage: null,
    active_runs: [],
    pending_approvals: [],
    diff: null,
    artifacts: [],
    recent_events: [],
    finalized_turns: [],
    latest_switch: null,
  };
}

function createSource(driverId: string): WorkroomSource {
  const host: ChannelHost = {
    join: () => {
      queueMicrotask(() => {
        channel.applyJoinReply(snapshot(driverId));
        view.sync();
      });
    },
    pullSnapshot: () => undefined,
  };
  const channel = new WorkroomChannel(host);
  const view = createWorkroomView(channel);
  channel.connect();
  return {
    workroomId: FIXTURE_WORKROOM,
    taskId: TASK,
    channel,
    view,
    state: () => "live",
    send: (kind, payload, clientMsgId) => {
      channel.beginCommand(kind, clientMsgId ?? "cmd-bind", payload);
      view.sync();
      return clientMsgId ?? "cmd-bind";
    },
    history: () => Promise.resolve(null),
  };
}

function fetchUrl(input: RequestInfo | URL): string {
  if (typeof input === "string") return input;
  return input instanceof URL ? input.href : input.url;
}

function renderBoundWorkroom(options: { readonly driverId?: string; readonly onBound?: () => void }): void {
  const Router = createRouter({
    history: memoryHistory("/portal/workrooms/bind-test"),
    base: "/portal",
    routes: [
      {
        path: "*rest",
        component: () => {
          const source = createSource(options.driverId ?? FIXTURE_USER.id);
          const [bound, setBound] = createSignal(false);
          return (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              <WorkroomPage
                source={source}
                meta={{
                  taskId: TASK,
                  repo: "symmetry",
                  reference: "SYM-047B",
                  title: "Explicit worktree binding",
                  currentUserName: "Han",
                  hostInstanceId: bound() ? SECOND_INSTANCE : null,
                  hostHostname: bound() ? "laptop-b" : null,
                  boundWorktreePath: bound() ? "/srv/b" : null,
                  ownedInstances: OWNED_INSTANCES,
                  onBound: () => {
                    setBound(true);
                    options.onBound?.();
                  },
                }}
                userId={FIXTURE_USER.id}
              />
            </AppShell>
          );
        },
      },
    ],
  });
  render(() => <Router>{(routed) => routed.children}</Router>);
}

function RetryHarness(props: { readonly onBound: () => void; readonly onReady: (advance: () => void) => void }): JSX.Element {
  const [revision, setRevision] = createSignal(4);
  const [bound, setBound] = createSignal(false);
  onSettled(() => {
    props.onReady(() => setRevision(5));
  });
  return (
    <Show when={!bound()}>
      <BindWorktreeDialog
        taskId={TASK}
        driverRevision={revision()}
        isDriver={true}
        ownedInstances={OWNED_INSTANCES}
        onBound={() => {
          setBound(true);
          props.onBound();
        }}
      />
    </Show>
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("0047b BindWorktree UI", () => {
  it("selects an enrolled instance and registered worktree, sends Bind, and shows the bound host", async () => {
    const onBound = vi.fn();
    const calls: { readonly url: string; readonly method: string | undefined; readonly body: Record<string, unknown> }[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const body = typeof init?.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : {};
      calls.push({ url: fetchUrl(input), method: init?.method, body });
      return Promise.resolve(
        jsonResponse({
          task_id: TASK,
          host_instance_id: SECOND_INSTANCE,
          worktree_id: SECOND_WORKTREE,
          local_worktree_id: SECOND_LOCAL,
          driver_revision: 4,
          replayed: false,
        }),
      );
    });
    renderBoundWorkroom({ onBound });
    await settle();

    const trigger = requireElement(
      [...document.querySelectorAll<HTMLButtonElement>("button")].find((button) => button.textContent.trim() === "Bind Worktree"),
      "Bind Worktree trigger",
    );
    await userEvent.click(trigger);
    await until(() => document.querySelector<HTMLSelectElement>('select[aria-label="Enrolled instance"]'));

    const instanceSelect = requireElement(
      document.querySelector<HTMLSelectElement>('select[aria-label="Enrolled instance"]'),
      "instance select",
    );
    const worktreeSelect = requireElement(
      document.querySelector<HTMLSelectElement>('select[aria-label="Registered worktree"]'),
      "worktree select",
    );
    expect([...instanceSelect.options].map((option) => option.value)).toEqual([FIRST_INSTANCE, SECOND_INSTANCE]);
    expect([...worktreeSelect.options].map((option) => option.value)).toEqual([FIRST_LOCAL]);

    await userEvent.selectOptions(instanceSelect, SECOND_INSTANCE);
    await until(() => worktreeSelect.value === SECOND_LOCAL);
    const submit = requireElement(
      [...document.querySelectorAll<HTMLButtonElement>("button")].find(
        (button) => button.textContent.trim() === "Bind Selected Worktree",
      ),
      "Bind Selected Worktree button",
    );
    expect(submit.disabled).toBe(false);
    await userEvent.click(submit);

    await until(() => document.body.textContent.includes("/srv/b"));
    expect(calls).toHaveLength(1);
    const call = requireElement(calls[0], "fetch call");
    expect(call.url).toBe(`/api/v2/tasks/${TASK}/bind`);
    expect(call.method).toBe("POST");
    expect(call.body).toMatchObject({
      instance_id: SECOND_INSTANCE,
      local_worktree_id: SECOND_LOCAL,
      expected_driver_revision: 4,
    });
    expect(call.body.client_command_id).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    );
    expect(onBound).toHaveBeenCalledTimes(1);
    expect(document.body.textContent).toContain("laptop-b");
    expect(document.body.textContent).toContain("/srv/b");
    expect(document.body.textContent).not.toContain("Bind Worktree");
  });

  it("disables Bind for a non-driver and shows why", async () => {
    renderBoundWorkroom({ driverId: "0193ad10-0000-7000-8000-0000000000b2" });
    await settle();
    const trigger = requireElement(
      [...document.querySelectorAll<HTMLButtonElement>("button")].find((button) => button.textContent.trim() === "Bind Worktree"),
      "Bind Worktree trigger",
    );
    await userEvent.click(trigger);
    await until(() => document.body.textContent.includes("Only the current task driver can bind a worktree."));
    const submit = requireElement(
      [...document.querySelectorAll<HTMLButtonElement>("button")].find(
        (button) => button.textContent.trim() === "Bind Selected Worktree",
      ),
      "Bind Selected Worktree button",
    );
    expect(submit.disabled).toBe(true);
  });

  it("retries an unknown Bind outcome with the original payload and command id", async () => {
    let bound = false;
    const onBound = vi.fn(() => {
      bound = true;
    });
    let advanceRevision: (() => void) | undefined;
    const calls: { readonly url: string; readonly method: string | undefined; readonly body: Record<string, unknown> }[] = [];
    let attempt = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      attempt += 1;
      const body = typeof init?.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : {};
      calls.push({ url: fetchUrl(input), method: init?.method, body });
      if (attempt === 1) return Promise.reject(new Error("response lost"));
      return Promise.resolve(
        jsonResponse({
          task_id: TASK,
          host_instance_id: SECOND_INSTANCE,
          worktree_id: SECOND_WORKTREE,
          local_worktree_id: SECOND_LOCAL,
          driver_revision: 4,
          replayed: true,
        }),
      );
    });
    render(() => (
      <RetryHarness
        onBound={onBound}
        onReady={(advance) => {
          advanceRevision = advance;
        }}
      />
    ));

    const trigger = requireElement(
      [...document.querySelectorAll<HTMLButtonElement>("button")].find((button) => button.textContent.trim() === "Bind Worktree"),
      "Bind Worktree trigger",
    );
    await userEvent.click(trigger);
    await until(() => document.querySelector<HTMLSelectElement>('select[aria-label="Enrolled instance"]'));
    const instanceSelect = requireElement(
      document.querySelector<HTMLSelectElement>('select[aria-label="Enrolled instance"]'),
      "instance select",
    );
    await userEvent.selectOptions(instanceSelect, SECOND_INSTANCE);
    await until(() => document.querySelector<HTMLSelectElement>('select[aria-label="Registered worktree"]')?.value === SECOND_LOCAL);

    const submit = (): HTMLButtonElement =>
      requireElement(
        [...document.querySelectorAll<HTMLButtonElement>("button")].find(
          (button) => button.textContent.trim() === "Bind Selected Worktree",
        ),
        "Bind Selected Worktree button",
      );
    await userEvent.click(submit());
    await until(() => document.body.textContent.includes("Control is unreachable."));
    expect(calls).toHaveLength(1);
    requireElement(advanceRevision, "revision setter")();
    await settle();
    expect(document.body.textContent).toContain("Driver rev: 5");

    await userEvent.click(submit());
    await until(() => calls.length === 2 && bound);
    const firstCall = requireElement(calls[0], "first fetch call");
    const secondCall = requireElement(calls[1], "retry fetch call");
    expect(secondCall.body).toEqual(firstCall.body);
    expect(secondCall.body.expected_driver_revision).toBe(4);
    expect(secondCall.body.client_command_id).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    );
    expect(onBound).toHaveBeenCalledTimes(1);
  });
});
