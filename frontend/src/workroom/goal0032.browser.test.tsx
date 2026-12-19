import { createRouter, memoryHistory } from "@solidjs/router";
import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "../styles/app.css";
import { WorkroomChannel, type ChannelHost } from "../lib/workroom-channel.ts";
import { createWorkroomView, type WorkroomView } from "../lib/workroom-store.ts";
import type { DriverState, JoinSnapshot, LatestSwitchProjection, RoomEvent } from "../lib/wire-schemas.ts";
import { createPortalSocket, connectWorkroom, type ConnectionState, type WorkroomConnection } from "../lib/workroom-socket.ts";
import { AppShell } from "../shell/app-shell.tsx";
import { FIXTURE_WORKROOM, FIXTURE_WRITER_RUN, fixtureEventId } from "./fixture-data.ts";
import type { WorkroomSource } from "./source.ts";
import { FIXTURE_USER } from "./fixture-workroom.tsx";
import { WorkroomPage } from "./workroom-page.tsx";

const OTHER_USER = "0193ad10-0000-7000-8000-0000000000b2";
const TASK = "0193ad10-0000-7000-8000-0000000000bb";
const SWITCH = "0193ad16-0000-7000-8000-0000000000f1";
const APPROVAL = "0193ad15-0000-7000-8000-000000000001";
const TURN = { run_id: FIXTURE_WRITER_RUN, turn_id: "turn-ui" };
const TURN_X = { run_id: OTHER_USER, turn_id: "turn-absent" };
const AT = "2026-12-10T10:00:00Z";
const WORKROOM_ID = FIXTURE_WORKROOM;

async function settle(ms = 80): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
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

function buttonByText(label: string): HTMLButtonElement {
  return requireElement(
    [...document.querySelectorAll<HTMLButtonElement>("button")].find((button) => button.textContent.trim() === label),
    `button ${label}`,
  );
}

function buttonContaining(text: string): HTMLButtonElement {
  return requireElement(
    [...document.querySelectorAll<HTMLButtonElement>("button")].find((button) => button.textContent.includes(text)),
    `button containing ${text}`,
  );
}

function tabStarting(prefix: string): HTMLElement {
  return requireElement(
    [...document.querySelectorAll<HTMLElement>('[role="tab"]')].find((button) => button.textContent.startsWith(prefix)),
    `tab ${prefix}`,
  );
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), { status, headers: { "content-type": "application/json" } });
}

function messageEvent(seq: number, body: string): RoomEvent {
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: FIXTURE_WORKROOM,
    seq,
    id: fixtureEventId(seq),
    kind: "message",
    author_kind: "user",
    author_user_id: FIXTURE_USER.id,
    occurred_at: AT,
    payload: { body },
  };
}

function baseSnapshot(roomSeq: number, recentEvents: readonly RoomEvent[], overrides: Partial<JoinSnapshot> = {}): JoinSnapshot {
  return {
    mode: "snapshot",
    room_seq: roomSeq,
    state_version: 1,
    redaction_version: 0,
    active_turns: [],
    driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 4, execution_mode: "interactive", mode_generation: 2 },
    worktree_claim: {
      instance_id: "0193ad13-0000-7000-8000-0000000000f1",
      worktree_id: "0193ad13-0000-7000-8000-0000000000f2",
      owner_run_id: FIXTURE_WRITER_RUN,
      active_switch_id: null,
      fenced_until_stop_of_run_id: null,
      lock_version: 1,
    },
    contract_revision: null,
    plan: [],
    gdd_stage: null,
    active_runs: [{ run_id: FIXTURE_WRITER_RUN, access_mode: "writer", agent_profile: "codex", active_turn_id: TURN.turn_id, state: "running" }],
    pending_approvals: [],
    diff: null,
    artifacts: [],
    recent_events: [...recentEvents],
    finalized_turns: [],
    latest_switch: null,
    ...overrides,
  };
}

const latestSwitch: LatestSwitchProjection = {
  switch_id: SWITCH,
  from_run_id: FIXTURE_WRITER_RUN,
  to_agent_profile: "omp",
  state: "completed",
  fidelity: {
    converted: true,
    installed: true,
    loaded: true,
    resumed: true,
    seeded_target_session_id: "seed-ui",
    observed_native_session_id: "native-ui",
    losses: {
      encrypted_thinking_stripped: 0,
      role_flattened: 0,
      aborted_partial_tool: 0,
      truncated_tool_output: 0,
      fallback_constructed_context: 0,
    },
  },
};

function renderWorkroom(source: () => WorkroomSource, meta: { readonly taskId?: string } = {}): void {
  const Router = createRouter({
    history: memoryHistory("/portal/workrooms/goal0032"),
    base: "/portal",
    routes: [
      {
        path: "*rest",
        component: () => (
          <AppShell user={FIXTURE_USER} onlineCount={1}>
            <WorkroomPage
              source={source()}
              meta={{
                ...(meta.taskId === undefined ? {} : { taskId: meta.taskId }),
                repo: "symmetry",
                reference: "SYM-032",
                title: "Thin projection workroom",
                currentUserName: "Han",
              }}
              userId={FIXTURE_USER.id}
            />
          </AppShell>
        ),
      },
    ],
  });
  render(() => <Router>{(routed) => routed.children}</Router>);
}

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.restoreAllMocks();
});

describe("Goal 0032 Workroom browser projection", () => {
  it("renders timeline, streaming previews, and inspector panels from the server projection", async () => {
    const snapshot = baseSnapshot(2, [messageEvent(1, "Initial timeline message"), messageEvent(2, "Second timeline message")], {
      driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 4, execution_mode: "interactive", mode_generation: 2 },
      active_turns: [TURN],
      plan: [
        { item_key: "plan-1", title: "Projection step", state: "in_progress", ordinal: 0 },
        { item_key: "plan-2", title: "Next step", state: "pending", ordinal: 1 },
      ],
      diff: {
        branch: "main",
        head: "a".repeat(40),
        dirty: true,
        changed_paths: 2,
        patch_preview: "--- a/app.ts\n+++ b/app.ts\n@@ -1 +1,2 @@\n-old\n+new\n",
      },
      pending_approvals: [
        {
          approval_id: APPROVAL,
          run_id: FIXTURE_WRITER_RUN,
          turn_id: TURN.turn_id,
          status: "pending",
          payload: { tool_name: "bash", command: "pnpm test", summary: "Run verification" },
        },
      ],
      latest_switch: latestSwitch,
    });
    let source!: WorkroomSource;
    const host: ChannelHost = {
      join: () => {
        queueMicrotask(() => {
          channel.applyJoinReply(snapshot);
          view.sync();
        });
      },
      pullSnapshot: () => undefined,
    };
    let channel!: WorkroomChannel;
    let view!: WorkroomView;
    renderWorkroom(() => {
      channel = new WorkroomChannel(host);
      view = createWorkroomView(channel);
      channel.connect();
      source = {
        workroomId: FIXTURE_WORKROOM,
        channel,
        view,
        state: () => "live",
        send: (kind, payload, clientMsgId) => {
          channel.beginCommand(kind, clientMsgId ?? "cmd-fixture", payload);
          view.sync();
          return clientMsgId ?? "cmd-fixture";
        },
        history: () => Promise.resolve(null),
      };
      return source;
    });
    await until(() => document.body.textContent.includes("Initial timeline message"));
    expect(document.body.textContent).toContain("Second timeline message");

    expect(document.body.textContent).toContain("app.ts");
    await userEvent.click(tabStarting("Plan"));
    await settle();
    expect(document.body.textContent).toContain("Projection step");
    expect(document.body.textContent).toContain("Next step");
    await userEvent.click(tabStarting("Participants"));
    await settle();
    expect(document.body.textContent).toContain("Pending Tool Approvals");
    expect(document.body.textContent).toContain("bash");
    expect(document.body.textContent).toContain("Run verification");
    expect(document.body.textContent).toContain("Switch progress");
    expect(document.body.textContent).toContain("completed");
    expect(document.body.textContent).toContain("resumed");
    expect(document.body.textContent).toContain("rev 4");

    // Streaming previews render only for turns in authoritative active_turns and end on the finalizing event.
    channel.receiveTokenDelta({ ...TURN, chunk_seq: 1, text: "Streaming preview text" });
    view.sync();
    view.flushStreams();
    await settle();
    expect(document.body.textContent).toContain("Streaming preview text");
    channel.receiveTokenDelta({ ...TURN_X, chunk_seq: 1, text: "Inactive preview text" });
    view.sync();
    view.flushStreams();
    await settle();
    expect(document.body.textContent).not.toContain("Inactive preview text");

    channel.receiveFrame({
      schema_version: "symmetry.v2.room_event",
      workroom_id: FIXTURE_WORKROOM,
      seq: 3,
      id: fixtureEventId(3),
      kind: "message",
      author_kind: "agent",
      author_agent_profile: "codex",
      source_run_id: TURN.run_id,
      source_turn_id: TURN.turn_id,
      occurred_at: AT,
      payload: { body: "Finalized answer" },
    });
    view.sync();
    await settle();
    expect(document.body.textContent).toContain("Finalized answer");
    expect(document.body.textContent).not.toContain("Streaming preview text");
  });

  it("recovers from a gap and reconnect via a single authoritative server snapshot", async () => {
    const joins: { afterSeq: number; redactionVersion: number }[] = [];
    let pulls = 0;
    let channel!: WorkroomChannel;
    let view!: WorkroomView;
    let source!: WorkroomSource;
    const host: ChannelHost = {
      join: (afterSeq, redactionVersion) => {
        joins.push({ afterSeq, redactionVersion });
        queueMicrotask(() => {
          const events =
            afterSeq === 0
              ? [messageEvent(1, "Before gap message")]
              : [messageEvent(5, "Recovered from snapshot"), messageEvent(6, "After reconnect snapshot")];
          channel.applyJoinReply(baseSnapshot(afterSeq === 0 ? 1 : 6, events));
          view.sync();
        });
      },
      pullSnapshot: () => {
        pulls += 1;
      },
    };
    renderWorkroom(() => {
      channel = new WorkroomChannel(host);
      view = createWorkroomView(channel);
      channel.connect();
      source = {
        workroomId: FIXTURE_WORKROOM,
        channel,
        view,
        state: () => "live",
        send: () => "",
        history: () => Promise.resolve(null),
      };
      return source;
    });
    await until(() => document.body.textContent.includes("Before gap message"));

    channel.receiveFrame(messageEvent(5, "Out of order never rendered"));
    view.sync();
    flush();
    await settle(30);
    expect(pulls).toBe(1);
    expect(channel.phase).toBe("joining");
    expect(document.body.textContent).not.toContain("Before gap message");
    expect(document.body.textContent).not.toContain("Out of order never rendered");
    channel.applyJoinReply(
      baseSnapshot(5, [messageEvent(3, "Snapshot three"), messageEvent(4, "Snapshot four"), messageEvent(5, "Recovered from snapshot")]),
    );
    view.sync();
    await settle();
    expect(pulls).toBe(1);
    expect(channel.roomSeq).toBe(5);
    expect(document.body.textContent).toContain("Recovered from snapshot");
    expect(document.body.textContent).not.toContain("Before gap message");
    expect(document.body.textContent).not.toContain("Out of order never rendered");

    channel.connectionLost();
    channel.connect();
    expect(joins.at(-1)).toEqual({ afterSeq: 5, redactionVersion: 0 });
    await until(() => document.body.textContent.includes("After reconnect snapshot"));
    expect(channel.roomSeq).toBe(6);
    expect(document.body.textContent).not.toContain("Out of order never rendered");
  });

  it("sends Pause & Take Over, Take Driver, Switch Agent, and Redact over HTTP and shows pending until receipts arrive", async () => {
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
    const server = new FakeServer();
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
      close(): void {
        this.readyState = 3;
      }
      receive(message: Message): void {
        this.onmessage?.({ data: JSON.stringify(message) });
      }
    }

    const driverOther: DriverState = { driver_user_id: OTHER_USER, driver_revision: 4, execution_mode: "gdd", mode_generation: 2 };
    const snapshot = baseSnapshot(1, [messageEvent(1, "Redact me please")], {
      driver: driverOther,
      active_turns: [TURN],
      pending_approvals: [
        {
          approval_id: APPROVAL,
          run_id: FIXTURE_WRITER_RUN,
          turn_id: TURN.turn_id,
          status: "pending",
          payload: { tool_name: "bash", command: "pnpm test" },
        },
      ],
    });

    const socket = createPortalSocket({ transport: FakeTransport, reconnectAfterMs: () => 10, rejoinAfterMs: () => 10, timeout: 200 });
    socket.connect();
    let connection!: WorkroomConnection;
    let source!: WorkroomSource;
    const [state, setState] = createSignal<ConnectionState>("connecting");
    renderWorkroom(
      () => {
        connection = connectWorkroom(WORKROOM_ID, { socket, taskId: TASK });
        connection.onState((next) => setState(next));
        source = {
          workroomId: WORKROOM_ID,
          taskId: TASK,
          channel: connection.channel,
          view: connection.view,
          state,
          send: connection.send,
          history: () => Promise.resolve(null),
        };
        return source;
      },
      { taskId: TASK },
    );

    const join = await until(() => server.joins[0]);
    server.reply(join, "ok", {
      schema_version: "symmetry.v2.workroom_join",
      mode: "snapshot",
      workroom_id: WORKROOM_ID,
      room_seq: snapshot.room_seq,
      state_version: snapshot.state_version,
      redaction_version: snapshot.redaction_version,
      active_turns: snapshot.active_turns,
      snapshot: {
        driver: { user_id: driverOther.driver_user_id, revision: driverOther.driver_revision, execution_mode: driverOther.execution_mode, mode_generation: driverOther.mode_generation },
        worktree_claim: snapshot.worktree_claim,
        contract_revision: null,
        plan: snapshot.plan,
        gdd_stage: null,
        active_runs: snapshot.active_runs,
        pending_approvals: snapshot.pending_approvals,
        diff: null,
        artifacts: [],
        recent_events: snapshot.recent_events,
        finalized_turns: [],
        latest_switch: null,
      },
    });
    await until(() => connection.channel.phase === "live");
    await until(() => document.body.textContent.includes("Redact me please"));

    const calls: { url: string; method: string; headers: Record<string, string>; body: Record<string, unknown> }[] = [];
    const resolvers = new Map<string, (response: Response) => void>();
    vi.spyOn(window, "fetch").mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const headers = Object.fromEntries(new Headers(init?.headers).entries());
      const body = typeof init?.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : {};
      calls.push({ url, method: init?.method ?? "GET", headers, body });
      const deferred = Promise.withResolvers<Response>();
      resolvers.set(url, deferred.resolve);
      return deferred.promise;
    });

    // Pause & Take Over (header, auto mode)
    const pauseButton = buttonByText("Pause & Take Over");
    await userEvent.click(pauseButton);
    await until(() => calls.length === 1);
    expect(calls[0]).toMatchObject({
      url: `/api/v2/tasks/${TASK}/pause-takeover`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: { task_id: TASK, expected_driver_revision: 4, expected_mode_generation: 2 },
    });
    const pauseCommand = source.view.commands().findLast((command) => command.kind === "pause_takeover");
    expect(source.view.commands().find((command) => command.clientMsgId === pauseCommand?.clientMsgId)?.status).toBe("pending");
    await until(() => pauseButton.textContent.trim() === "Requesting takeover…");
    expect(pauseButton.disabled).toBe(true);
    resolvers.get(`/api/v2/tasks/${TASK}/pause-takeover`)?.(jsonResponse({
      replayed: false,
      driver_revision: 5,
      mode_generation: 3,
      pausing: true,
      fenced_effects: [],
      abort_commands: [],
      event_seq: 2,
      event: null,
    }));
    await until(() => source.view.commands().find((command) => command.clientMsgId === pauseCommand?.clientMsgId)?.status === "synced");

    // Take Driver (inspector Participants tab)
    await userEvent.click(tabStarting("Participants"));
    await settle();
    const takeButton = buttonByText("Take Driver");
    await userEvent.click(takeButton);
    await until(() => calls.length === 2);
    expect(calls[1]).toMatchObject({
      url: `/api/v2/tasks/${TASK}/driver`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: { task_id: TASK, expected_driver_user_id: OTHER_USER, expected_driver_revision: 4 },
    });
    await until(() => takeButton.textContent.trim() === "Requesting takeover…");
    expect(takeButton.disabled).toBe(true);
    resolvers.get(`/api/v2/tasks/${TASK}/driver`)?.(jsonResponse({
      replayed: false,
      driver_revision: 5,
      mode_generation: 2,
      pausing: false,
      fenced_effects: [],
      abort_commands: [],
      event_seq: 2,
      event: {
        schema_version: "symmetry.v2.room_event",
        workroom_id: WORKROOM_ID,
        seq: 2,
        id: fixtureEventId(2),
        kind: "driver_changed",
        author_kind: "system",
        occurred_at: AT,
        payload: {
          previous_driver_user_id: OTHER_USER,
          driver_user_id: FIXTURE_USER.id,
          driver_revision: 5,
          mode_generation: 2,
          execution_mode: "gdd",
          reason: "takeover",
        },
      },
    }));
    server.push(join, "room:state_updated", {
      workroom_id: WORKROOM_ID,
      room_seq: 2,
      state_version: 2,
      redaction_version: 0,
      driver: { user_id: FIXTURE_USER.id, revision: 5, execution_mode: "gdd", mode_generation: 2 },
      worktree_claim: snapshot.worktree_claim,
      active_runs: snapshot.active_runs,
      active_turns: snapshot.active_turns,
      gdd_stage: null,
      plan: snapshot.plan,
      diff: snapshot.diff,
      pending_approvals: snapshot.pending_approvals,
      latest_switch: snapshot.latest_switch,
    });
    await until(() => source.view.driver()?.driver_user_id === FIXTURE_USER.id);
    await settle();

    // Switch Agent
    await userEvent.click(buttonByText("Switch Agent"));
    await settle();
    const drainButton = buttonContaining("Drain & Switch");
    await userEvent.click(drainButton);
    await until(() => calls.length === 3);
    expect(calls[2]).toMatchObject({
      url: `/api/v2/tasks/${TASK}/switch`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: { task_id: TASK, from_run_id: FIXTURE_WRITER_RUN, expected_driver_revision: 5 },
    });
    await until(() => drainButton.textContent.trim() === "Draining…");
    expect(drainButton.disabled).toBe(true);
    resolvers.get(`/api/v2/tasks/${TASK}/switch`)?.(jsonResponse({ switch_id: SWITCH, state: "pending", event: null, replayed: false, approval_events: [] }, 202));
    const switchCommand = source.view.commands().findLast((command) => command.kind === "switch_agent");
    await until(() => source.view.commands().find((command) => command.clientMsgId === switchCommand?.clientMsgId)?.status === "synced");
    await userEvent.keyboard("{Escape}");
    await settle();

    // Redact (timeline action)
    const redactButton = requireElement(document.querySelector<HTMLButtonElement>('[aria-label="Redact event #1"]'), "redact button");
    await userEvent.click(redactButton);
    await until(() => calls.length === 4);
    expect(calls[3]).toMatchObject({
      url: `/api/v2/workrooms/${WORKROOM_ID}/events/1/redact`,
      method: "POST",
      headers: { "x-symmetry-protocol-version": "2.1.0" },
      body: { seq: 1 },
    });
    await until(() => redactButton.textContent.trim() === "Redacting…");
    expect(redactButton.disabled).toBe(true);
    resolvers.get(`/api/v2/workrooms/${WORKROOM_ID}/events/1/redact`)?.(jsonResponse({ event: null, redaction_version: 1, replayed: false }));
    const pull = await until(() => server.commands.find((message) => message[3] === "pull_events"));
    expect(pull[4]).toEqual({ after_seq: 0 });
    server.reply(pull, "ok", {
      schema_version: "symmetry.v2.workroom_join",
      mode: "snapshot",
      workroom_id: WORKROOM_ID,
      room_seq: 1,
      state_version: 1,
      redaction_version: 1,
      active_turns: [TURN],
      snapshot: {
        driver: { user_id: FIXTURE_USER.id, revision: 5, execution_mode: "gdd", mode_generation: 2 },
        worktree_claim: snapshot.worktree_claim,
        contract_revision: null,
        plan: [],
        gdd_stage: null,
        active_runs: snapshot.active_runs,
        pending_approvals: snapshot.pending_approvals,
        diff: null,
        artifacts: [],
        recent_events: [],
        finalized_turns: [],
        latest_switch: null,
      },
    });
    await until(() => connection.channel.phase === "live" && connection.channel.redactionVersion === 1);
    await settle();
    expect(document.body.textContent).not.toContain("Redact me please");
    expect(calls.every((call) => call.headers["x-symmetry-protocol-version"] === "2.1.0")).toBe(true);
    connection.dispose();
    socket.disconnect();
    expect(source.workroomId).toBe(WORKROOM_ID);
  });
});

