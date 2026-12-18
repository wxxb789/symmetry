import type { JSX } from "@solidjs/web";
import { cleanup, render } from "@solidjs/testing-library";
import { createRouter, memoryHistory } from "@solidjs/router";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "./styles/app.css";
import BoardPage, { BoardView } from "./board/board-page.tsx";
import { readPreference, writePreference } from "./lib/persist.ts";
import type { BoardResponse, BoardTask } from "./lib/portal-schemas.ts";
import { WorkroomChannel, type ChannelHost } from "./lib/workroom-channel.ts";
import { createWorkroomView } from "./lib/workroom-store.ts";
import { uuidv7 } from "./lib/uuidv7.ts";
import type { JoinSnapshot } from "./lib/wire-schemas.ts";
import { resetArchiveInvalidationBusForTests } from "./sessions/archive-invalidation.ts";
import SessionsPage from "./sessions/sessions-page.tsx";
import { AppShell } from "./shell/app-shell.tsx";
import { FIXTURE_USER } from "./workroom/fixture-workroom.tsx";
import { FIXTURE_WORKROOM, fixtureFrames } from "./workroom/fixture-data.ts";
import type { WorkroomSource } from "./workroom/source.ts";
import { WorkroomPage } from "./workroom/workroom-page.tsx";

async function settle(ms = 120): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "content-type": "application/json" },
  });
}

function createControlledSource(initialSnapshot: JoinSnapshot): WorkroomSource {
  const [state, setState] = createSignal<"connecting" | "live" | "offline">("live");
  const host: ChannelHost = {
    join: () => {
      queueMicrotask(() => {
        channel.applyJoinReply(initialSnapshot);
        view.sync();
        setState("live");
      });
    },
    pullSnapshot: () => undefined,
  };
  const channel = new WorkroomChannel(host);
  const view = createWorkroomView(channel);
  channel.connect();
  return {
    workroomId: FIXTURE_WORKROOM,
    channel,
    view,
    state,
    send: (kind, payload, clientMsgId = uuidv7()) => {
      channel.beginCommand(kind, clientMsgId, payload);
      view.sync();
      return clientMsgId;
    },
    history: () => Promise.resolve({ events: [], redaction_version: channel.redactionVersion }),
  };
}

afterEach(() => {
  cleanup();
  localStorage.clear();
  resetArchiveInvalidationBusForTests();
  vi.restoreAllMocks();
});

describe("Goal 0016 Stage 3 Round 3 adversarial browser verifications", () => {
  it("P1-04: Quarantine receipt arriving AFTER navigating Back from /archive/:id to /sessions?view=memory evicts pre-commit note & history on the new route root", async () => {
    document.documentElement.dataset["theme"] = "light";
    const sessionA = "0193ad10-0000-7000-8000-00000000c101";
    const turnIdA = "0193ad10-0000-7000-8000-00000000c301";
    const noteId = "0193ad10-0000-7000-8000-00000000cn01";
    const revSecret = "0193ad10-0000-7000-8000-00000000cr01";
    const revClean = "0193ad10-0000-7000-8000-00000000cr02";

    let quarantineCommitted = false;
    let resolveQuarantine: ((r: Response) => void) | null = null;

    vi.spyOn(window, "fetch").mockImplementation((input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url === "/portal/api/archive/sessions" || url.startsWith("/portal/api/archive/sessions?")) {
        return Promise.resolve(
          jsonResponse({
            mode: "browse",
            query: "",
            sessions: [
              {
                session_id: sessionA,
                native_session_id: "codex-c1",
                title: "Session C1",
                harness_kind: "codex",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 10,
                incarnation_seq: 1,
              },
            ],
            turn_hits: [],
            has_more: false,
            next_cursor: null,
            turns_has_more: false,
            turns_next_cursor: null,
          }),
        );
      }
      if (url.includes(`/portal/api/archive/sessions/${sessionA}/turns`)) {
        return Promise.resolve(
          jsonResponse({
            session: {
              session_id: sessionA,
              native_session_id: "codex-c1",
              title: "Session C1",
              harness_kind: "codex",
              project_id: "0193ad10-0000-7000-8000-000000000010",
              user_id: FIXTURE_USER.id,
              member_name: "Han",
              turn_count: 10,
              incarnation_seq: 1,
            },
            turns: [
              {
                turn_id: turnIdA,
                session_id: sessionA,
                incarnation_seq: 1,
                turn_seq: 7,
                role: "assistant",
                files_touched: [],
                content_text: quarantineCommitted ? "" : "Secret turn 7 content",
                is_quarantined: quarantineCommitted,
                is_imported_seed: false,
              },
            ],
            has_older: false,
            has_newer: false,
          }),
        );
      }
      if (url.startsWith("/portal/api/archive/memory-notes") && url.includes("/revisions")) {
        return Promise.resolve(
          jsonResponse({
            note_id: noteId,
            revisions: quarantineCommitted
              ? [
                  {
                    revision_id: revClean,
                    revision: 2,
                    title: "Clean Post-Quarantine Title",
                    summary_line: "Safe summary",
                    body_markdown: "Safe body",
                    authored_by_kind: "human",
                    human_verified: true,
                    disposition: "approved",
                    citations: [],
                  },
                ]
              : [
                  {
                    revision_id: revSecret,
                    revision: 1,
                    title: "PRE_COMMIT_SECRET_NOTE_TITLE",
                    summary_line: "Derived from secret",
                    body_markdown: "PRE_COMMIT_SECRET_BODY",
                    authored_by_kind: "dream_worker",
                    human_verified: false,
                    disposition: "approved",
                    citations: [{ turn_id: turnIdA, session_id: sessionA, incarnation_seq: 1, turn_seq: 7, excerpt: "Secret" }],
                  },
                ],
            has_more: false,
            next_cursor: null,
          }),
        );
      }
      if (url.startsWith("/portal/api/archive/memory-notes")) {
        return Promise.resolve(
          jsonResponse({
            notes: quarantineCommitted
              ? []
              : [
                  {
                    note_id: noteId,
                    project_id: "0193ad10-0000-7000-8000-000000000010",
                    slug: "secret-note",
                    category: "architecture_decision",
                    state: "active",
                    lock_version: 1,
                    pinned: false,
                    revision_count: 2,
                    current_revision: {
                      revision_id: revSecret,
                      revision: 1,
                      title: "PRE_COMMIT_SECRET_NOTE_TITLE",
                      summary_line: "Derived from secret",
                      body_markdown: "PRE_COMMIT_SECRET_BODY",
                      authored_by_kind: "dream_worker",
                      human_verified: false,
                      disposition: "approved",
                      citations: [{ turn_id: turnIdA, session_id: sessionA, incarnation_seq: 1, turn_seq: 7, excerpt: "Secret" }],
                    },
                    pending_proposals: [],
                    revisions: [],
                  },
                ],
            has_more: false,
            next_cursor: null,
          }),
        );
      }
      if (url === "/api/v2/archive/quarantine" && init?.method === "POST") {
        // Hold quarantine commit pending until AFTER the user navigates Back!
        const deferred = Promise.withResolvers<Response>();
        resolveQuarantine = deferred.resolve;
        return deferred.promise;
      }
      return Promise.resolve(jsonResponse({}));
    });

    const history = memoryHistory("/portal/sessions?view=memory");
    // Distinct route keys matching production router.tsx (`/sessions` vs `/archive/:sessionId`)
    const Router = createRouter({
      history,
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => <AppShell user={FIXTURE_USER} onlineCount={1}>{p.children}</AppShell>,
          children: [
            { path: "/sessions", component: SessionsPage },
            { path: "/archive/:sessionId", component: SessionsPage },
          ],
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(150);

    // 1. Click citation -> mounts distinct `/archive/:sessionId` route root!
    expect(document.body.textContent).toContain("PRE_COMMIT_SECRET_NOTE_TITLE");
    const citeBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("#t7"));
    expect(citeBtn).toBeDefined();
    if (citeBtn !== undefined) await userEvent.click(citeBtn);
    await settle(150);
    expect(document.body.textContent).toContain("Secret turn 7 content");

    // 2. Click Quarantine (stays PENDING!)
    const qBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Quarantine");
    expect(qBtn).toBeDefined();
    if (qBtn !== undefined) await userEvent.click(qBtn);
    await settle(50);
    expect(resolveQuarantine).not.toBeNull();

    // 3. Navigate Back to `/sessions?view=memory` BEFORE quarantine commits -> disposes `/archive/:id` root and mounts NEW `/sessions` root!
    history.back();
    await settle(150);
    // Pre-commit list loaded onto the NEW `/sessions` root
    expect(document.body.textContent).toContain("PRE_COMMIT_SECRET_NOTE_TITLE");
    // Open history drawer so pre-commit revision history is also cached on the NEW root
    const menuBtn = [...document.querySelectorAll("button")].find((b) => b.getAttribute("aria-label")?.startsWith("Actions for ") === true);
    if (menuBtn !== undefined) await userEvent.click(menuBtn);
    await settle(60);
    const histBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("History (2)"));
    if (histBtn !== undefined) await userEvent.click(histBtn);
    await settle(100);

    // 4. Now Control commits quarantine -> shared bus MUST evict stale note & history on the NEW `/sessions` root!
    quarantineCommitted = true;
    const finishQ = resolveQuarantine as ((r: Response) => void) | null;
    if (finishQ !== null) {
      finishQ(jsonResponse({ turn_ids: [turnIdA], redacted_revisions: [revSecret] }));
    }
    await settle(150);
    expect(document.body.textContent).not.toContain("PRE_COMMIT_SECRET_NOTE_TITLE");
    expect(document.body.textContent).not.toContain("PRE_COMMIT_SECRET_BODY");
  });

  it("P2-01: Failed exact archive read disowns previous transcript and Quarantine controls under the new URL", async () => {
    const sessionOk = "0193ad10-0000-7000-8000-00000000d101";
    const sessionFail = "0193ad10-0000-7000-8000-00000000d202";

    vi.spyOn(window, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.startsWith("/portal/api/archive/sessions?")) {
        return Promise.resolve(
          jsonResponse({
            mode: "browse",
            query: "",
            sessions: [
              {
                session_id: sessionOk,
                native_session_id: "ok-1",
                title: "Healthy Session",
                harness_kind: "codex",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 1,
                incarnation_seq: 1,
              },
              {
                session_id: sessionFail,
                native_session_id: "fail-2",
                title: "Broken Session",
                harness_kind: "omp",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 1,
                incarnation_seq: 1,
              },
            ],
            turn_hits: [],
            has_more: false,
            next_cursor: null,
          }),
        );
      }
      if (url.includes(`/portal/api/archive/sessions/${sessionOk}/turns`)) {
        return Promise.resolve(
          jsonResponse({
            session: {
              session_id: sessionOk,
              native_session_id: "ok-1",
              title: "Healthy Session",
              harness_kind: "codex",
              project_id: "0193ad10-0000-7000-8000-000000000010",
              user_id: FIXTURE_USER.id,
              member_name: "Han",
              turn_count: 1,
              incarnation_seq: 1,
            },
            turns: [
              {
                turn_id: "0193ad10-0000-7000-8000-00000000dt01",
                session_id: sessionOk,
                incarnation_seq: 1,
                turn_seq: 1,
                role: "assistant",
                files_touched: [],
                content_text: "HEALTHY_SESSION_TRANSCRIPT_BODY",
                is_quarantined: false,
                is_imported_seed: false,
              },
            ],
            has_older: false,
            has_newer: false,
          }),
        );
      }
      if (url.includes(`/portal/api/archive/sessions/${sessionFail}/turns`)) {
        return Promise.resolve(jsonResponse({ error: "not_found" }, 404));
      }
      if (url.startsWith("/portal/api/archive/memory-notes")) {
        return Promise.resolve(jsonResponse({ notes: [], has_more: false, next_cursor: null }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    const Router = createRouter({
      history: memoryHistory(`/portal/archive/${sessionOk}?incarnation=1`),
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => <AppShell user={FIXTURE_USER} onlineCount={1}>{p.children}</AppShell>,
          children: [
            { path: "/sessions", component: SessionsPage },
            { path: "/archive/:sessionId", component: SessionsPage },
          ],
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(150);
    expect(document.body.textContent).toContain("HEALTHY_SESSION_TRANSCRIPT_BODY");
    expect([...document.querySelectorAll("button")].some((b) => b.textContent.trim() === "Quarantine")).toBe(true);

    // Click Broken Session -> exact read returns 404 -> previous transcript & Quarantine MUST be cleared!
    const brokenBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("Broken Session"));
    expect(brokenBtn).toBeDefined();
    if (brokenBtn !== undefined) await userEvent.click(brokenBtn);
    await settle(150);
    expect(document.body.textContent).toContain("Failed to load transcript");
    expect(document.body.textContent).not.toContain("HEALTHY_SESSION_TRANSCRIPT_BODY");
    expect([...document.querySelectorAll("button")].some((b) => b.textContent.trim() === "Quarantine")).toBe(false);
  });

  it("P2-03, P2-04, P2-06: Silent NO_REPLY drains queued steer with zero chunks; valid zero-file candidate consents while malformed rejects; daemon real `tool`+`summary` renders", async () => {
    const runSilent = "0193ad12-0000-7000-8000-0000000000c2";
    const approvalReal = "0193ad15-0000-7000-8000-000000000002";
    const snapshot: JoinSnapshot = {
      mode: "snapshot",
      room_seq: 5,
      state_version: 1,
      redaction_version: 0,
      recent_events: fixtureFrames(1, 5),
      finalized_turns: [],
      active_turns: [{ run_id: runSilent, turn_id: "t-silent-1" }],
      driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 3, execution_mode: "interactive", mode_generation: 1 },
      plan: [],
      contract_revision: null,
      worktree_claim: null,
      gdd_stage: null,
      active_runs: [{ run_id: runSilent, access_mode: "writer", agent_profile: "codex", active_turn_id: "t-silent-1", state: "running" }],
      // P2-06: Daemon's REAL approval payload uses `tool` + `summary` (no `tool_name`!)
      pending_approvals: [
        {
          approval_id: approvalReal,
          run_id: runSilent,
          turn_id: "t-silent-1",
          status: "pending",
          payload: { tool: "bash", summary: "Run schema verification script" },
        },
      ],
      diff: null,
      artifacts: [],
      latest_switch: null,
    };
    let source!: WorkroomSource;

    const Router = createRouter({
      history: memoryHistory("/portal/workrooms/wr-r3?tab=participants"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => {
            source = createControlledSource(snapshot);
            return (
              <AppShell user={FIXTURE_USER} onlineCount={1}>
                <WorkroomPage
                  source={source}
                  meta={{
                    repo: "symmetry",
                    reference: "SYM-300",
                    title: "R3 Surface Verification",
                    hostHostname: "dev-box",
                    relayTransfers: [
                      {
                        transfer_id: "tr-empty-valid",
                        candidate_oid: "1111111111111111111111111111111111111111",
                        file_manifest_sha256: "2222222222222222222222222222222222222222222222222222222222222222",
                        manifest: { entries: [], total_bytes: 0 },
                        excluded_paths: [],
                        target_instance_id: "0193ad10-0000-7000-8000-000000000i01",
                        target_hostname: "bob-box",
                        target_owner_user_id: "u-bob",
                        target_owner_name: "Bob",
                        state: "staged",
                        expires_at: "2026-12-10T12:00:00Z",
                      },
                      {
                        transfer_id: "tr-malformed",
                        candidate_oid: "3333333333333333333333333333333333333333",
                        file_manifest_sha256: "4444444444444444444444444444444444444444444444444444444444444444",
                        manifest: {},
                        excluded_paths: [],
                        target_instance_id: "0193ad10-0000-7000-8000-000000000i01",
                        target_hostname: "bob-box",
                        target_owner_user_id: "u-bob",
                        target_owner_name: "Bob",
                        state: "staged",
                        expires_at: "2026-12-10T12:00:00Z",
                      },
                    ],
                  }}
                  userId={FIXTURE_USER.id}
                />
              </AppShell>
            );
          },
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(120);

    // P2-06: Renders daemon's real `tool: "bash"` and `summary`!
    expect(document.body.textContent).toContain("bash");
    expect(document.body.textContent).toContain("Run schema verification script");

    // P2-04: Valid empty manifest shows "0 files (empty worktree delta, 0 B)" and ENABLED Record Consent,
    // while malformed `{}` manifest disables Record Consent!
    const relayBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Relay");
    expect(relayBtn).toBeDefined();
    if (relayBtn !== undefined) await userEvent.click(relayBtn);
    await settle(60);
    expect(document.body.textContent).toContain("0 files (empty worktree delta, 0 B)");
    const consentButtons = [...document.querySelectorAll("button")].filter((b) => b.textContent.trim() === "Record Consent");
    expect(consentButtons).toHaveLength(2);
    expect(consentButtons[0]?.disabled).toBe(false);
    expect(consentButtons[1]?.disabled).toBe(true);
    await userEvent.keyboard("{Escape}");
    await settle(40);

    // P2-03: Queue a steer while active turn has ZERO streaming chunks -> silent NO_REPLY `receiveTurnEnded` drains it!
    const textarea = document.querySelector<HTMLTextAreaElement>("textarea");
    expect(textarea).not.toBeNull();
    if (textarea !== null) {
      await userEvent.fill(textarea, "Queued After Silent NO_REPLY");
      await settle(30);
      const qBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Queue steer");
      if (qBtn !== undefined) await userEvent.click(qBtn);
      await settle(40);
      expect(source.view.commands().some((c) => c.body === "Queued After Silent NO_REPLY")).toBe(false);

      // Zero chunks ever arrived -> receiveTurnEnded MUST bump revision and drain queued steer!
      source.channel.receiveTurnEnded({ run_id: runSilent, turn_id: "t-silent-1" });
      source.view.sync();
      await settle(80);
      expect(source.view.commands().some((c) => c.body === "Queued After Silent NO_REPLY")).toBe(true);
    }
  });

  it("P2-07: Rejecting a Board move under filter A while switching to filter B never overwrites filter B or leaves rejected optimistic state", async () => {
    const taskA: BoardTask = {
      id: "task-filter-a",
      reference: "SYM-10",
      number: 10,
      project_id: "p1",
      project_slug: "sym",
      project_name: "Symmetry",
      title: "Filter A Task",
      state: "open",
      lock_version: 1,
      execution_mode: "interactive",
      mode_generation: 1,
      driver_user_id: FIXTURE_USER.id,
      driver_name: "Han",
      driver_revision: 1,
      host_instance_id: null,
      workroom_id: "wr-10",
      default_agent_profile: "codex",
      room_seq: 1,
      updated_at: "2026-12-10T10:00:00Z",
      inserted_at: "2026-12-10T09:00:00Z",
    };
    const taskB: BoardTask = {
      ...taskA,
      id: "task-filter-b",
      reference: "SYM-20",
      number: 20,
      title: "Filter B Task",
      state: "done",
      workroom_id: "wr-20",
    };

    let rejectMove: ((r: Response) => void) | null = null;
    vi.spyOn(window, "fetch").mockImplementation((input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/portal/api/tasks/task-filter-a/state") && init?.method === "PUT") {
        const deferred = Promise.withResolvers<Response>();
        rejectMove = deferred.resolve;
        return deferred.promise;
      }
      if (url.startsWith("/portal/api/board")) {
        const parsed = new URL(url, window.location.origin);
        const stateParam = parsed.searchParams.get("state");
        return Promise.resolve(
          jsonResponse({
            projects: [{ id: "p1", name: "Symmetry", slug: "sym" }],
            tasks: stateParam === "done" ? [taskB] : [taskA],
            workrooms: [],
            has_more: false,
            next_cursor: null,
          }),
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const Router = createRouter({
      history: memoryHistory("/portal/projects?state=open"),
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => <AppShell user={FIXTURE_USER} onlineCount={1}>{p.children}</AppShell>,
          children: [{ path: "/projects", component: () => <BoardPage title="Projects & Tasks" /> }],
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(150);
    expect(document.body.textContent).toContain("Filter A Task");

    // Initiate move on Filter A Task (optimistic -> stays pending)
    const stateSelect = document.querySelector<HTMLElement>('[role="combobox"][aria-label="State for SYM-10"]');
    expect(stateSelect).not.toBeNull();
    if (stateSelect !== null) {
      await userEvent.click(stateSelect);
      await settle(40);
      const doneOpt = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((el) => el.textContent.trim() === "Done");
      expect(doneOpt).toBeDefined();
      if (doneOpt !== undefined) await userEvent.click(doneOpt);
      await settle(40);
    }

    // Switch filter dropdown to "done" (Filter B) BEFORE Filter A's PUT rejects!
    const filterSelect = document.querySelector<HTMLElement>('[role="combobox"][aria-label="Filter by state"]');
    expect(filterSelect).not.toBeNull();
    if (filterSelect !== null) {
      await userEvent.click(filterSelect);
      await settle(40);
      const doneFilterOpt = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((el) => el.textContent.trim() === "Done");
      expect(doneFilterOpt).toBeDefined();
      if (doneFilterOpt !== undefined) await userEvent.click(doneFilterOpt);
      await settle(120);
    }
    expect(document.body.textContent).toContain("Filter B Task");
    expect(document.body.textContent).not.toContain("Filter A Task");

    // Now reject Filter A's move -> MUST NOT overwrite Filter B view with Filter A rows!
    const finishReject = rejectMove as ((r: Response) => void) | null;
    if (finishReject !== null) {
      finishReject(jsonResponse({ error: "version_conflict" }, 409));
    }
    await settle(150);
    expect(document.body.textContent).toContain("Filter B Task");
    expect(document.body.textContent).not.toContain("Filter A Task");
  });

  it("P2-09: Scroll preservation survives a second loading refresh AND remounting without clobbering saved offset to 0", async () => {
    const tasks: BoardTask[] = Array.from({ length: 40 }, (_, i) => ({
      id: `task-p209-${String(i)}`,
      reference: `SYM-${String(i + 1)}`,
      number: i + 1,
      project_id: "p1",
      project_slug: "sym",
      project_name: "Symmetry",
      title: `Scrollable Task ${String(i + 1)}`,
      state: "open",
      lock_version: 1,
      execution_mode: "interactive",
      mode_generation: 1,
      driver_user_id: FIXTURE_USER.id,
      driver_name: "Han",
      driver_revision: 1,
      host_instance_id: null,
      workroom_id: `wr-${String(i)}`,
      default_agent_profile: "codex",
      room_seq: 1,
      updated_at: "2026-12-10T10:00:00Z",
      inserted_at: "2026-12-10T09:00:00Z",
    }));
    const boardData: BoardResponse = { projects: [{ id: "p1", name: "Symmetry", slug: "sym" }], tasks, workrooms: [] };
    writePreference("scroll:route:board", "280");

    const [loading, setLoading] = createSignal(false);
    const [data, setData] = createSignal<BoardResponse | null>(boardData);
    const [mounted, setMounted] = createSignal(true);

    const Router = createRouter({
      history: memoryHistory("/portal/projects"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <div style={{ height: "400px", display: "flex" }}>
              {mounted() ? <BoardView data={data()} loading={loading()} error={null} /> : <div>Other route</div>}
            </div>
          ),
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(100);
    let scroller = document.querySelector<HTMLDivElement>("main > div.overflow-y-auto");
    expect(scroller?.scrollTop).toBe(280);

    // Trigger a SECOND loading refresh (replaces table with loading placeholder -> DOM scrollTop resets to 0)
    setLoading(true);
    await settle(60);
    // Saved offset MUST NOT be clobbered to 0/null during loading!
    expect(readPreference("scroll:route:board")).toBe("280");

    // Second load completes -> restores 280 again!
    setData({ ...boardData });
    setLoading(false);
    await settle(100);
    scroller = document.querySelector<HTMLDivElement>("main > div.overflow-y-auto");
    expect(scroller?.scrollTop).toBe(280);

    // Navigate away (unmount) and remount -> still restores 280!
    setMounted(false);
    await settle(60);
    expect(readPreference("scroll:route:board")).toBe("280");
    setMounted(true);
    await settle(100);
    scroller = document.querySelector<HTMLDivElement>("main > div.overflow-y-auto");
    expect(scroller?.scrollTop).toBe(280);
  });
});
