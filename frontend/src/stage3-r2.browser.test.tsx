import { cleanup, render } from "@solidjs/testing-library";
import { createRouter, memoryHistory } from "@solidjs/router";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "./styles/app.css";
import { BoardView } from "./board/board-page.tsx";
import { readPreference, writePreference } from "./lib/persist.ts";
import type { BoardResponse, BoardTask } from "./lib/portal-schemas.ts";
import { WorkroomChannel, type ChannelHost } from "./lib/workroom-channel.ts";
import { createWorkroomView, type WorkroomView } from "./lib/workroom-store.ts";
import { uuidv7 } from "./lib/uuidv7.ts";
import type { JoinSnapshot } from "./lib/wire-schemas.ts";
import SessionsPage from "./sessions/sessions-page.tsx";
import { AppShell } from "./shell/app-shell.tsx";
import { FIXTURE_USER } from "./workroom/fixture-workroom.tsx";
import { FIXTURE_WORKROOM, fixtureEventId, fixtureFrames } from "./workroom/fixture-data.ts";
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

function createControlledSource(initialSnapshot: JoinSnapshot, initialState: "connecting" | "live" | "offline" = "live"): {
  source: WorkroomSource;
  setState: (next: "connecting" | "live" | "offline") => void;
} {
  const [state, setState] = createSignal<"connecting" | "live" | "offline">(initialState);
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
    setState,
    source: {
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
    },
  };
}

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.restoreAllMocks();
});

describe("Goal 0016 Stage 3 Round 2 adversarial browser verifications", () => {
  it("P1-04 & P2-01: Quarantine evicts loaded + in-flight non-citation revision history via redacted_revisions AND Back navigation restores prior archive coordinates", async () => {
    document.documentElement.dataset["theme"] = "light";
    const sessionA = "0193ad10-0000-7000-8000-00000000a101";
    const sessionB = "0193ad10-0000-7000-8000-00000000b202";
    const turnIdA = "0193ad10-0000-7000-8000-000000000301";
    const note1Id = "0193ad10-0000-7000-8000-00000000n001";
    const note2Id = "0193ad10-0000-7000-8000-00000000n002";
    const revHistRedacted = "0193ad10-0000-7000-8000-00000000r001";
    const revCurrentClean = "0193ad10-0000-7000-8000-00000000r002";
    const revUncitedInput = "0193ad10-0000-7000-8000-00000000r003";

    let quarantined = false;
    let resolveInFlightHistory: ((r: Response) => void) | null = null;
    let historyCallCount = 0;

    vi.spyOn(window, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url === "/portal/api/archive/sessions" || url.startsWith("/portal/api/archive/sessions?")) {
        return Promise.resolve(
          jsonResponse({
            mode: "browse",
            query: "",
            sessions: [
              {
                session_id: sessionA,
                native_session_id: "codex-a",
                title: "Session A",
                harness_kind: "codex",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 350,
                incarnation_seq: 2,
              },
              {
                session_id: sessionB,
                native_session_id: "omp-b",
                title: "Session B",
                harness_kind: "omp",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 5,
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
        const parsed = new URL(url, window.location.origin);
        const inc = Number(parsed.searchParams.get("incarnation") ?? "2");
        return Promise.resolve(
          jsonResponse({
            session: {
              session_id: sessionA,
              native_session_id: "codex-a",
              title: "Session A",
              harness_kind: "codex",
              project_id: "0193ad10-0000-7000-8000-000000000010",
              user_id: FIXTURE_USER.id,
              member_name: "Han",
              turn_count: 350,
              incarnation_seq: inc,
            },
            turns: [
              {
                turn_id: turnIdA,
                session_id: sessionA,
                incarnation_seq: inc,
                turn_seq: inc === 1 ? 1 : 301,
                role: "assistant",
                files_touched: [],
                content_text: quarantined ? "" : inc === 1 ? "Incarnation 1 text" : "Turn 301 secret source",
                is_quarantined: quarantined,
                is_imported_seed: false,
              },
            ],
            has_older: false,
            has_newer: false,
          }),
        );
      }
      if (url.includes(`/portal/api/archive/sessions/${sessionB}/turns`)) {
        return Promise.resolve(
          jsonResponse({
            session: {
              session_id: sessionB,
              native_session_id: "omp-b",
              title: "Session B",
              harness_kind: "omp",
              project_id: "0193ad10-0000-7000-8000-000000000010",
              user_id: FIXTURE_USER.id,
              member_name: "Han",
              turn_count: 5,
              incarnation_seq: 1,
            },
            turns: [
              {
                turn_id: "0193ad10-0000-7000-8000-000000000002",
                session_id: sessionB,
                incarnation_seq: 1,
                turn_seq: 2,
                role: "assistant",
                files_touched: [],
                content_text: "Session B turn body",
                is_quarantined: false,
                is_imported_seed: false,
              },
            ],
            has_older: false,
            has_newer: false,
          }),
        );
      }
      if (url.startsWith("/portal/api/archive/memory-notes/") && url.includes("/revisions")) {
        historyCallCount += 1;
        if (historyCallCount === 1) {
          // First history open on note1 loads revHistRedacted immediately
          return Promise.resolve(
            jsonResponse({
              note_id: note1Id,
              revisions: [
                {
                  revision_id: revCurrentClean,
                  revision: 2,
                  title: "Safe Current Title",
                  summary_line: "Safe current",
                  body_markdown: "Safe body",
                  authored_by_kind: "human",
                  human_verified: true,
                  disposition: "approved",
                  citations: [],
                },
                {
                  revision_id: revHistRedacted,
                  revision: 1,
                  title: "OLD_SECRET_HISTORICAL_TITLE",
                  summary_line: "old secret",
                  body_markdown: "old secret body",
                  authored_by_kind: "dream_worker",
                  human_verified: false,
                  disposition: "superseded",
                  citations: [],
                },
              ],
              has_more: true,
              next_cursor: "2",
            }),
          );
        }
        if (historyCallCount === 2) {
          // Second click ("Load older revisions") stays in-flight until AFTER quarantine!
          const deferred = Promise.withResolvers<Response>();
          resolveInFlightHistory = deferred.resolve;
          return deferred.promise;
        }
        return Promise.resolve(
          jsonResponse({
            note_id: note1Id,
            revisions: [
              {
                revision_id: revCurrentClean,
                revision: 2,
                title: "Safe Current Title",
                summary_line: "Safe current",
                body_markdown: "Safe body",
                authored_by_kind: "human",
                human_verified: true,
                disposition: "approved",
                citations: [],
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
            notes: quarantined
              ? [
                  {
                    note_id: note1Id,
                    project_id: "0193ad10-0000-7000-8000-000000000010",
                    slug: "clean-now",
                    category: "architecture_decision",
                    state: "active",
                    lock_version: 2,
                    pinned: false,
                    revision_count: 1,
                    current_revision: {
                      revision_id: revCurrentClean,
                      revision: 2,
                      title: "Safe Current Title",
                      summary_line: "Safe current",
                      body_markdown: "Safe body",
                      authored_by_kind: "human",
                      human_verified: true,
                      disposition: "approved",
                      citations: [],
                    },
                    pending_proposals: [],
                    revisions: [],
                  },
                ]
              : [
                  {
                    note_id: note1Id,
                    project_id: "0193ad10-0000-7000-8000-000000000010",
                    slug: "clean-now",
                    category: "architecture_decision",
                    state: "active",
                    lock_version: 2,
                    pinned: false,
                    revision_count: 2,
                    current_revision: {
                      revision_id: revCurrentClean,
                      revision: 2,
                      title: "Safe Current Title",
                      summary_line: "Safe current",
                      body_markdown: "Safe body",
                      authored_by_kind: "human",
                      human_verified: true,
                      disposition: "approved",
                      citations: [],
                    },
                    pending_proposals: [],
                    revisions: [],
                  },
                  {
                    note_id: note2Id,
                    project_id: "0193ad10-0000-7000-8000-000000000010",
                    slug: "uncited-dep",
                    category: "repo_gotcha",
                    state: "active",
                    lock_version: 1,
                    pinned: false,
                    revision_count: 1,
                    current_revision: {
                      revision_id: revUncitedInput,
                      revision: 1,
                      title: "UNCITED_INPUT_DEPENDENCY_LEAK",
                      summary_line: "derived without citation",
                      body_markdown: "UNCITED_BODY_SECRET",
                      authored_by_kind: "dream_worker",
                      human_verified: false,
                      disposition: "approved",
                      citations: [],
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
      if (url === "/api/v2/archive/quarantine") {
        quarantined = true;
        return Promise.resolve(
          jsonResponse({
            quarantined_turns: 1,
            turn_ids: [turnIdA],
            affected_sessions: [sessionA],
            redacted_revisions: [revHistRedacted, revUncitedInput],
          }),
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const history = memoryHistory(`/portal/archive/${sessionA}?incarnation=2#turn-301`);
    const ArchiveRouter = createRouter({
      history,
      base: "/portal",
      routes: [
        {
          path: "/archive/:sessionId",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              <SessionsPage />
            </AppShell>
          ),
        },
        {
          path: "/sessions",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              <SessionsPage />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <ArchiveRouter>{(r) => r.children}</ArchiveRouter>);
    await settle(150);

    // 1. Open Memory tab -> verify uncited-input note is shown, open History on note1 -> loads OLD_SECRET_HISTORICAL_TITLE
    const memTab = [...document.querySelectorAll('[role="tab"]')].find((b) => b.textContent.trim() === "Team Dreaming Memory");
    expect(memTab).toBeDefined();
    if (memTab !== undefined) await userEvent.click(memTab);
    await settle(100);
    expect(document.body.textContent).toContain("UNCITED_INPUT_DEPENDENCY_LEAK");

    const menuBtn = [...document.querySelectorAll("button")].find((b) => b.getAttribute("aria-label")?.startsWith("Actions for ") === true);
    expect(menuBtn).toBeDefined();
    if (menuBtn !== undefined) await userEvent.click(menuBtn);
    await settle(60);
    const histBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("History (2)"));
    expect(histBtn).toBeDefined();
    if (histBtn !== undefined) await userEvent.click(histBtn);
    await settle(100);
    expect(document.body.textContent).toContain("OLD_SECRET_HISTORICAL_TITLE");

    // Start an in-flight older-revisions fetch BEFORE quarantine fires
    const olderBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Load older revisions");
    expect(olderBtn).toBeDefined();
    if (olderBtn !== undefined) await userEvent.click(olderBtn);
    await settle(40);

    // Switch back to Transcript tab and quarantine turn 301
    const txTab = [...document.querySelectorAll('[role="tab"]')].find((b) => b.textContent.trim() === "Transcript Reader");
    if (txTab !== undefined) await userEvent.click(txTab);
    await settle(60);
    const qBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Quarantine");
    expect(qBtn).toBeDefined();
    if (qBtn !== undefined) await userEvent.click(qBtn);
    await settle(120);

    // Resolve stale in-flight history fetch AFTER quarantine -> MUST be discarded by historyGeneration fence!
    const staleHist = resolveInFlightHistory as ((r: Response) => void) | null;
    if (staleHist !== null) {
      staleHist(
        jsonResponse({
          note_id: note1Id,
          revisions: [
            {
              revision_id: revHistRedacted,
              revision: 1,
              title: "STALE_INFLIGHT_HISTORY_LEAK",
              summary_line: "leak",
              body_markdown: "leak",
              authored_by_kind: "dream_worker",
              human_verified: false,
              disposition: "superseded",
              citations: [],
            },
          ],
          has_more: false,
          next_cursor: null,
        }),
      );
    }
    await settle(80);

    // Switch back to Memory tab -> NEITHER OLD_SECRET_HISTORICAL_TITLE, UNCITED_INPUT_DEPENDENCY_LEAK, nor STALE_INFLIGHT_HISTORY_LEAK remain!
    if (memTab !== undefined) await userEvent.click(memTab);
    await settle(100);
    expect(document.body.textContent).toContain("Safe Current Title");
    expect(document.body.textContent).not.toContain("OLD_SECRET_HISTORICAL_TITLE");
    expect(document.body.textContent).not.toContain("UNCITED_INPUT_DEPENDENCY_LEAK");
    expect(document.body.textContent).not.toContain("STALE_INFLIGHT_HISTORY_LEAK");

    // 2. P2-01: Navigate to Session B, then exercise REAL browser Back -> restores Session A inc 2 #turn-301 & focuses it!
    if (txTab !== undefined) await userEvent.click(txTab);
    await settle(50);
    const sessBBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("Session B"));
    expect(sessBBtn).toBeDefined();
    if (sessBBtn !== undefined) await userEvent.click(sessBBtn);
    await settle(100);
    expect(document.body.textContent).toContain("Session B turn body");

    history.back();
    await settle(150);
    expect(document.getElementById("turn-301")).not.toBeNull();
    expect(document.getElementById("turn-301")?.dataset["highlighted"]).toBe("true");
    expect(document.activeElement).toBe(document.getElementById("turn-301"));
  });

  it("P1-05, P2-03, P2-04, P2-06: Live worktree_claim enables Switch Agent + correlates switch_id completion/resume; Composer drains after draft B ACK and on restore; Pull Consent decodes manifest.entries; Inspector clears last approval", async () => {
    document.documentElement.dataset["theme"] = "dark";
    const switchId = "0193ad16-0000-7000-8000-0000000000f1";
    const runLive = "0193ad12-0000-7000-8000-0000000000c1";
    const approvalLast = "0193ad15-0000-7000-8000-000000000001";

    // Open room BEFORE any writer holds the worktree claim (worktree_claim: null, 1 pending approval)
    const snapshot: JoinSnapshot = {
      mode: "snapshot",
      room_seq: 10,
      state_version: 1,
      redaction_version: 0,
      recent_events: fixtureFrames(1, 10),
      finalized_turns: [],
      active_turns: [{ run_id: runLive, turn_id: "t-live-1" }],
      driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 5, execution_mode: "interactive", mode_generation: 1 },
      plan: [{ item_key: "step-a", title: "Step A", state: "pending", ordinal: 0 }],
      contract_revision: null,
      worktree_claim: null,
      gdd_stage: null,
      active_runs: [{ run_id: runLive, access_mode: "writer", agent_profile: "codex", active_turn_id: "t-live-1", state: "running" }],
      pending_approvals: [
        {
          approval_id: approvalLast,
          run_id: runLive,
          turn_id: "t-live-1",
          status: "pending",
          payload: { tool_name: "bash", command: "rm -rf /tmp/test" },
        },
      ],
      diff: null,
      artifacts: [],
      latest_switch: null,
    };
    let source!: WorkroomSource;

    const Router = createRouter({
      history: memoryHistory("/portal/workrooms/wr-live?tab=participants"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => {
            ({ source } = createControlledSource(snapshot));
            return (
              <AppShell user={FIXTURE_USER} onlineCount={1}>
                <WorkroomPage
                  source={source}
                meta={{
                  repo: "symmetry",
                  reference: "SYM-200",
                  title: "Live Projection Test",
                  hostHostname: "dev-box",
                  overviewPendingApprovals: snapshot.pending_approvals,
                  relayTransfers: [
                    {
                      transfer_id: "tr-1",
                      candidate_oid: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                      file_manifest_sha256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                      manifest: {
                        entries: [
                          { path: "daemon/cmd/symmetryd/main.go", size: 2048, mode: "100644", blob_oid: "1234567890abcdef" },
                        ],
                        total_bytes: 2048,
                      },
                      excluded_paths: [".env"],
                      target_instance_id: "0193ad10-0000-7000-8000-000000000i01",
                      target_hostname: "bob-workstation",
                      target_owner_user_id: "u-bob",
                      target_owner_name: "Bob",
                      state: "staged",
                      expires_at: "2026-12-10T12:00:00Z",
                    },
                  ],
                } as never}
                userId={FIXTURE_USER.id}
                />
              </AppShell>
            );
          },
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(150);

    // P2-06: Resolving the LAST pending approval clears it permanently (never falls back to initial overview list!)
    expect(document.body.textContent).toContain("rm -rf /tmp/test");
    source.channel.receiveFrame({
      schema_version: "symmetry.v2.room_event",
      workroom_id: FIXTURE_WORKROOM,
      seq: 11,
      id: fixtureEventId(11),
      kind: "approval_state",
      author_kind: "user",
      author_user_id: FIXTURE_USER.id,
      occurred_at: "2026-12-10T10:05:00Z",
      payload: { approval_request_id: approvalLast, status: "approved", run_id: runLive, turn_id: "t-live-1" },
    });
    source.channel.receiveRoomStateUpdated({
      workroom_id: FIXTURE_WORKROOM,
      room_seq: 11,
      state_version: 2,
      redaction_version: 0,
      driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 5, execution_mode: "interactive", mode_generation: 1 },
      worktree_claim: null,
      active_runs: [
        { run_id: runLive, access_mode: "writer", agent_profile: "codex", active_turn_id: "t-live-1", state: "running" },
      ],
      active_turns: [{ run_id: runLive, turn_id: "t-live-1" }],
      gdd_stage: null,
      plan: [{ item_key: "step-a", title: "Step A", state: "pending", ordinal: 0 }],
      diff: null,
      pending_approvals: [],
      latest_switch: null,
    });
    source.view.sync();
    await settle(60);
    expect(document.body.textContent).not.toContain("rm -rf /tmp/test");
    expect(document.body.textContent).not.toContain("Pending Tool Approvals");

    // P1-05: Open Switch Agent BEFORE writer acquires claim -> button is DISABLED!
    const switchBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Switch Agent");
    expect(switchBtn).toBeDefined();
    if (switchBtn !== undefined) await userEvent.click(switchBtn);
    await settle(60);
    const drainBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("Drain & Switch"));
    expect(drainBtn?.disabled).toBe(true);

    // Live `room:state_updated` arrives with writer claim -> button immediately ENABLES without reload!
    source.channel.receiveRoomStateUpdated({
      workroom_id: FIXTURE_WORKROOM,
      room_seq: 11,
      state_version: 3,
      redaction_version: 0,
      driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 5, execution_mode: "interactive", mode_generation: 1 },
      worktree_claim: {
        instance_id: "0193ad13-0000-7000-8000-0000000000f1",
        worktree_id: "0193ad13-0000-7000-8000-0000000000f2",
        owner_run_id: runLive,
        active_switch_id: null,
        fenced_until_stop_of_run_id: null,
        lock_version: 2,
      },
      active_runs: [
        { run_id: runLive, access_mode: "writer", agent_profile: "codex", active_turn_id: "t-live-1", state: "running" },
      ],
      active_turns: [{ run_id: runLive, turn_id: "t-live-1" }],
      gdd_stage: null,
      plan: [{ item_key: "step-a", title: "Step A", state: "pending", ordinal: 0 }],
      diff: null,
      pending_approvals: [],
      latest_switch: null,
    });
    source.view.sync();
    await settle(60);
    expect(drainBtn?.disabled).toBe(false);

    // Initiate switch -> accept with switch_id -> emit correlated completion + resume switch_receipt!
    if (drainBtn !== undefined) await userEvent.click(drainBtn);
    await settle(40);
    const swCmd = source.view.commands().findLast((c) => c.kind === "switch_agent");
    expect(swCmd?.payload["from_run_id"]).toBe(runLive);
    if (swCmd !== undefined) {
      source.channel.commandAccepted({ client_msg_id: swCmd.clientMsgId, status: "accepted", seq: 12, switch_id: switchId });
      source.view.sync();
      await settle(40);
      expect(document.body.textContent).toContain("awaiting physical WaitStopped proof");

      source.channel.receiveRoomStateUpdated({
        workroom_id: FIXTURE_WORKROOM,
        room_seq: 11,
        state_version: 4,
        redaction_version: 0,
        driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 5, execution_mode: "interactive", mode_generation: 1 },
        worktree_claim: {
          instance_id: "0193ad13-0000-7000-8000-0000000000f1",
          worktree_id: "0193ad13-0000-7000-8000-0000000000f2",
          owner_run_id: runLive,
          active_switch_id: null,
          fenced_until_stop_of_run_id: null,
          lock_version: 2,
        },
        active_runs: [{ run_id: runLive, access_mode: "writer", agent_profile: "codex", active_turn_id: "t-live-1", state: "running" }],
        active_turns: [{ run_id: runLive, turn_id: "t-live-1" }],
        gdd_stage: null,
        plan: [{ item_key: "step-a", title: "Step A", state: "pending", ordinal: 0 }],
        diff: null,
        pending_approvals: [],
        latest_switch: {
          switch_id: switchId,
          from_run_id: runLive,
          to_agent_profile: "omp",
          state: "completed",
          fidelity: {
            converted: true,
            installed: true,
            loaded: true,
            resumed: true,
            seeded_target_session_id: "seed-1",
            observed_native_session_id: "omp-sess-verified-42",
            losses: {
              encrypted_thinking_stripped: 0,
              role_flattened: 0,
              aborted_partial_tool: 0,
              truncated_tool_output: 0,
              fallback_constructed_context: 0,
            },
          },
        },
      });
      source.view.sync();
      await settle(60);
      expect(document.body.textContent).not.toContain("awaiting physical WaitStopped proof");
      expect(document.body.textContent).toContain("Switch completed & resumed (omp-sess-verified-42)");
    }
    await userEvent.keyboard("{Escape}");
    await settle(40);

    // P2-04: Relay Pull Consent decodes real `manifest.entries` + shows bound destination (no misleading selector)
    const relayBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Relay");
    expect(relayBtn).toBeDefined();
    if (relayBtn !== undefined) await userEvent.click(relayBtn);
    await settle(60);
    expect(document.body.textContent).toContain("daemon/cmd/symmetryd/main.go");
    expect(document.body.textContent).toContain("2.0 KiB");
    expect(document.body.textContent).toContain("bob-workstation");
    expect(document.querySelector('select[aria-label="Destination instance"]')).toBeNull();
    await userEvent.keyboard("{Escape}");
    await settle(40);

    // P2-03 ordering 1: Queue A -> send ordinary Draft B -> turn ends while B is in flight -> B ACKs -> A auto-drains!
    const textarea = document.querySelector<HTMLTextAreaElement>("textarea");
    expect(textarea).not.toBeNull();
    if (textarea !== null) {
      await userEvent.fill(textarea, "Queued Steer A");
      await settle(30);
      const qBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Queue steer");
      if (qBtn !== undefined) await userEvent.click(qBtn);
      await settle(30);

      await userEvent.fill(textarea, "Ordinary Draft B");
      await settle(30);
      const sendBtn = [...document.querySelectorAll("button[type='submit']")][0];
      if (sendBtn !== undefined) await userEvent.click(sendBtn);
      await settle(40);

      // Turn ends BEFORE Draft B is ACKed!
      source.channel.receiveTurnEnded({ run_id: runLive, turn_id: "t-live-1" });
      source.view.sync();
      await settle(40);
      // A must NOT have drained while B is still in flight
      expect(source.view.commands().some((c) => c.body === "Queued Steer A")).toBe(false);

      // Now ACK Draft B -> frees inFlight -> Queued Steer A MUST auto-drain immediately!
      const cmdB = source.view.commands().find((c) => c.body === "Ordinary Draft B");
      expect(cmdB).toBeDefined();
      if (cmdB !== undefined) {
        source.channel.commandAccepted({ client_msg_id: cmdB.clientMsgId, status: "accepted", seq: 13 });
        source.view.sync();
        await settle(80);
      }
      expect(source.view.commands().some((c) => c.body === "Queued Steer A")).toBe(true);
    }
  });

  it("P2-03 ordering 2: Persisted queued steer drains when restored into an already-confirmed-idle live room (and NOT while connecting/offline)", async () => {
    writePreference(`queued-steer:${FIXTURE_WORKROOM}`, "Restored Queued Steer");
    const idleSnapshot: JoinSnapshot = {
      mode: "snapshot",
      room_seq: 5,
      state_version: 1,
      redaction_version: 0,
      recent_events: fixtureFrames(1, 5),
      finalized_turns: [],
      active_turns: [],
      driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 1, execution_mode: "interactive", mode_generation: 1 },
      plan: [],
      contract_revision: null,
      worktree_claim: null,
      gdd_stage: null,
      active_runs: [],
      pending_approvals: [],
      diff: null,
      artifacts: [],
      latest_switch: null,
    };

    // Start in "connecting" state with a deferred join reply -> must NOT drain while offline/connecting!
    const [state, setState] = createSignal<"connecting" | "live" | "offline">("connecting");
    const host: ChannelHost = {
      join: () => undefined,
      pullSnapshot: () => undefined,
    };
    let channel!: WorkroomChannel;
    let view!: WorkroomView;
    let source!: WorkroomSource;

    const Router = createRouter({
      history: memoryHistory("/portal/workrooms/wr-restore"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => {
            channel = new WorkroomChannel(host);
            view = createWorkroomView(channel);
            channel.connect();
            source = {
              workroomId: FIXTURE_WORKROOM,
              channel,
              view,
              state,
              send: (kind, payload, clientMsgId = uuidv7()) => {
                channel.beginCommand(kind, clientMsgId, payload);
                view.sync();
                return clientMsgId;
              },
              history: () => Promise.resolve({ events: [], redaction_version: 0 }),
            };
            return (
              <AppShell user={FIXTURE_USER} onlineCount={1}>
                <WorkroomPage source={source} meta={{ repo: "symmetry", reference: "SYM-201", title: "Restore Test" }} userId={FIXTURE_USER.id} />
              </AppShell>
            );
          },
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(80);
    // Not yet confirmed live -> restored queue stays queued!
    expect(source.view.commands().some((c) => c.body === "Restored Queued Steer")).toBe(false);

    // Now authoritative snapshot confirms live & idle -> restored queue auto-drains!
    channel.applyJoinReply(idleSnapshot);
    view.sync();
    setState("live");
    await settle(80);
    expect(source.view.commands().some((c) => c.body === "Restored Queued Steer")).toBe(true);
  });

  it("P2-09: Deferred scroll restoration survives cold async remount without clamping or clobbering saved scrollTop", async () => {
    writePreference("scroll:route:board", "260");
    const tasks: BoardTask[] = Array.from({ length: 40 }, (_, i) => ({
      id: `task-${String(i)}`,
      reference: `SYM-${String(i + 1)}`,
      number: i + 1,
      project_id: "p1",
      project_slug: "sym",
      project_name: "Symmetry",
      title: `Scrollable Task Item ${String(i + 1)}`,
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
    const [loading, setLoading] = createSignal(true);
    const [data, setData] = createSignal<BoardResponse | null>(null);

    const Router = createRouter({
      history: memoryHistory("/portal/projects"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <div style={{ height: "400px", display: "flex" }}>
              <BoardView data={data()} loading={loading()} error={null} />
            </div>
          ),
        },
      ],
    });
    render(() => <Router>{(r) => r.children}</Router>);
    await settle(60);

    // Still loading: saved preference MUST NOT be overwritten with 0/null
    expect(readPreference("scroll:route:board")).toBe("260");

    // Async data arrives -> scroll container restores exact scrollTop = 260!
    setData(boardData);
    setLoading(false);
    await settle(100);
    const scroller = document.querySelector<HTMLDivElement>("main > div.overflow-y-auto");
    expect(scroller).not.toBeNull();
    expect(scroller?.scrollTop).toBe(260);
  });
});
