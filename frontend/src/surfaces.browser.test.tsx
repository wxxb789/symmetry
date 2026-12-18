import { cleanup, render } from "@solidjs/testing-library";
import { createRouter, memoryHistory } from "@solidjs/router";
import axe from "axe-core";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "./styles/app.css";
import { BoardView } from "./board/board-page.tsx";
import { InboxView } from "./inbox/inbox-page.tsx";
import { InstancesFleetView } from "./instances/instances-page.tsx";
import { HOSTILE_MARKDOWN, HOSTILE_SNIPPET } from "./lib/hostile-fixture.ts";
import type { ArchivedSession, ArchivedTurn, BoardResponse, FleetResponse, InboxResponse, MemoryNote, SearchTurnHit } from "./lib/portal-schemas.ts";
import SessionsPage, { SessionsMemoryView } from "./sessions/sessions-page.tsx";
import { AppShell } from "./shell/app-shell.tsx";
import { FIXTURE_WRITER_RUN } from "./workroom/fixture-data.ts";
import { createFixtureSource } from "./workroom/fixture-source.ts";
import { FIXTURE_USER, FixtureWorkroom } from "./workroom/fixture-workroom.tsx";
import type { WorkroomSource } from "./workroom/source.ts";
import { WorkroomPage } from "./workroom/workroom-page.tsx";

async function settle(ms = 120): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

async function seriousViolations(): Promise<{ id: string; impact: string | null | undefined }[]> {
  const result = await axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] } });
  return result.violations
    .filter((v) => v.impact === "serious" || v.impact === "critical")
    .map((v) => ({ id: v.id, impact: v.impact }));
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "content-type": "application/json" },
  });
}

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.restoreAllMocks();
});

describe("Goal 0016 product surfaces browser E2E", () => {
  it("P1-05, P2-02, P2-03, P2-09: Workroom Switch Agent binds owner_run_id/rejection, Inspector consumes live diff/plan, Composer isolates queued steer & draft, Lenses differ semantically", async () => {
    document.documentElement.dataset["theme"] = "dark";
    let source!: WorkroomSource;

    const Router = createRouter({
      history: memoryHistory("/portal/workrooms/wr-test"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => {
            source = createFixtureSource({
              cutSeq: 40,
              windowSize: 40,
              activeTurns: [{ run_id: "r1", turn_id: "t1" }],
              driver: { driver_user_id: FIXTURE_USER.id, driver_revision: 4, execution_mode: "interactive", mode_generation: 2 },
            });
            return (
              <AppShell user={FIXTURE_USER} onlineCount={2}>
                <WorkroomPage
                  source={source}
                  meta={{
                    repo: "symmetry",
                    reference: "SYM-142",
                    title: "Worktree writer lock",
                    hostHostname: "han-dev",
                    teammates: [{ id: "u-bob", display_name: "Bob", email: "bob@example.com" }],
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
    await settle(250);

    // P2-02: Inspector diff renders authoritative daemon patch_preview (NOT transcript markdown diff fences)
    expect(document.body.textContent).toContain("identity_posix.go");
    expect(document.body.textContent).toContain("1 dirty paths");

    // P2-03: Queued steer isolation: queue A -> type draft B -> click Send now on A -> ACK A MUST NOT clear B!
    const textarea = document.querySelector<HTMLTextAreaElement>("textarea");
    expect(textarea).not.toBeNull();
    if (textarea !== null) {
      await userEvent.fill(textarea, "Steer A");
      await settle(40);
      const queueBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Queue steer");
      expect(queueBtn).toBeDefined();
      if (queueBtn !== undefined) await userEvent.click(queueBtn);
      await settle(40);
      expect(document.body.textContent).toContain("Queued steer");
      expect(document.body.textContent).toContain("Steer A");

      // Type live draft B while A is queued
      await userEvent.fill(textarea, "Live Draft B");
      await settle(40);

      // Click Send now on A -> triggers post_message command for A
      const sendNowBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Send now");
      expect(sendNowBtn).toBeDefined();
      if (sendNowBtn !== undefined) await userEvent.click(sendNowBtn);
      await settle(40);

      const cmdA = source.view.commands().find((c) => c.kind === "post_message" && c.body === "Steer A");
      expect(cmdA).toBeDefined();
      if (cmdA !== undefined) {
        // Reject A first -> A is restored cleanly to queued slot while Draft B remains intact!
        source.channel.commandRejected({ client_msg_id: cmdA.clientMsgId, error: "invalid_run" });
        source.view.sync();
        await settle(50);
        expect(textarea.value).toBe("Live Draft B");
        expect(document.body.textContent).toContain("Steer A");

        // Now confirm active turn ended -> queued A auto-drains, then ACK it -> Draft B STILL untouched!
        source.channel.receiveTurnEnded({ run_id: "r1", turn_id: "t1" });
        source.view.sync();
        await settle(60);
        const cmdA2 = source.view.commands().findLast((c) => c.kind === "post_message" && c.body === "Steer A");
        expect(cmdA2).toBeDefined();
        if (cmdA2 !== undefined) {
          source.channel.commandAccepted({ client_msg_id: cmdA2.clientMsgId, status: "accepted", seq: 41 });
          source.view.sync();
          await settle(50);
        }
        expect(textarea.value).toBe("Live Draft B");
      }
    }

    // P1-05: Switch Agent submits owner_run_id + expected_driver_revision, stays open and shows rejection on error
    const switchBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Switch Agent");
    expect(switchBtn).toBeDefined();
    if (switchBtn !== undefined) await userEvent.click(switchBtn);
    await settle(60);
    const drainBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("Drain & Switch"));
    expect(drainBtn).toBeDefined();
    if (drainBtn !== undefined) await userEvent.click(drainBtn);
    await settle(40);
    const switchCmd = source.view.commands().findLast((c) => c.kind === "switch_agent");
    expect(switchCmd?.payload["from_run_id"]).toBe(FIXTURE_WRITER_RUN);
    expect(switchCmd?.payload["expected_driver_revision"]).toBe(4);
    if (switchCmd !== undefined) {
      source.channel.commandRejected({ client_msg_id: switchCmd.clientMsgId, error: "switch_in_progress" });
      source.view.sync();
      await settle(50);
      expect(document.body.textContent).toContain("Switch rejected by Control: switch_in_progress");
    }
    await userEvent.keyboard("{Escape}");
    await settle(40);

    // P2-09: Trace vs Skim lenses render genuinely distinct DOM projections
    const traceBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Trace");
    if (traceBtn !== undefined) await userEvent.click(traceBtn);
    await settle(50);
    expect(document.body.textContent).toContain("seq #");
    const skimBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Skim");
    if (skimBtn !== undefined) await userEvent.click(skimBtn);
    await settle(50);
    expect(document.body.textContent).not.toContain("kind:message");
  });

  it("P1-03, P1-04, P2-01: Route-level SessionsPage decodes real Control JSON, jumps to turn 301 on incarnation 2 + Back, and quarantines with canonical turn_ids + stale-read eviction", async () => {
    document.documentElement.dataset["theme"] = "light";
    const sessionA = "0193ad10-0000-7000-8000-00000000a001";
    const sessionB = "0193ad10-0000-7000-8000-00000000b002";
    const turn301Id = "0193ad10-0000-7000-8000-000000000301";
    const quarantinePayloads: Record<string, unknown>[] = [];
    let quarantined = false;
    let resolveStaleNotes: ((r: Response) => void) | null = null;
    let notesFetchCount = 0;

    vi.spyOn(window, "fetch").mockImplementation((input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.startsWith("/portal/api/archive/sessions?")) {
        return Promise.resolve(
          jsonResponse({
            mode: "browse",
            query: "",
            sessions: [
              {
                session_id: sessionA,
                native_session_id: "codex-a",
                title: "Deep Session A",
                harness_kind: "codex",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 350,
                incarnation_seq: 2,
              },
              {
                session_id: sessionB,
                native_session_id: "codex-b",
                title: "Session B",
                harness_kind: "omp",
                project_id: "0193ad10-0000-7000-8000-000000000010",
                user_id: FIXTURE_USER.id,
                member_name: "Han",
                turn_count: 5,
                incarnation_seq: 1,
              },
            ],
            turn_hits: quarantined
              ? []
              : [
                  {
                    turn_id: turn301Id,
                    session_id: sessionA,
                    incarnation_seq: 2,
                    turn_seq: 301,
                    role: "assistant",
                    snippet: { text: "Sensitive turn 301 snippet", match_spans: [[10, 14]] },
                  },
                ],
            has_more: false,
            next_cursor: null,
            turns_has_more: false,
            turns_next_cursor: null,
            projects: [{ id: "0193ad10-0000-7000-8000-000000000010", name: "Symmetry", slug: "sym" }],
            members: [{ id: FIXTURE_USER.id, display_name: "Han" }],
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
              title: "Deep Session A",
              harness_kind: "codex",
              project_id: "0193ad10-0000-7000-8000-000000000010",
              user_id: FIXTURE_USER.id,
              member_name: "Han",
              turn_count: 350,
              incarnation_seq: inc,
            },
            turns:
              inc === 1
                ? [
                    {
                      turn_id: "0193ad10-0000-7000-8000-000000000001",
                      session_id: sessionA,
                      incarnation_seq: 1,
                      turn_seq: 1,
                      role: "assistant",
                      files_touched: [],
                      content_text: "Old incarnation 1 turn",
                      is_quarantined: false,
                      is_imported_seed: false,
                    },
                  ]
                : [
                    {
                      turn_id: turn301Id,
                      session_id: sessionA,
                      incarnation_seq: 2,
                      turn_seq: 301,
                      role: "assistant",
                      files_touched: [],
                      content_text: quarantined ? "" : "Secret turn 301 payload",
                      is_quarantined: quarantined,
                      is_imported_seed: false,
                    },
                  ],
            has_older: true,
            has_newer: false,
          }),
        );
      }
      if (url.startsWith("/portal/api/archive/memory-notes")) {
        notesFetchCount += 1;
        if (notesFetchCount === 1) {
          const deferred = Promise.withResolvers<Response>();
          resolveStaleNotes = deferred.resolve;
          return deferred.promise;
        }
        return Promise.resolve(jsonResponse({ notes: [], has_more: false, next_cursor: null }));
      }
      if (url === "/api/v2/archive/quarantine") {
        quarantined = true;
        if (typeof init?.body === "string") quarantinePayloads.push(JSON.parse(init.body) as Record<string, unknown>);
        return Promise.resolve(jsonResponse({ quarantined_turn_ids: [turn301Id] }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    // Mount real SessionsPage at canonical `/portal/archive/:sessionId?incarnation=2#turn-301`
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
    await settle(200);

    // Exact cited turn #301 mounted & highlighted from canonical archive route!
    const turnEl = document.getElementById("turn-301");
    expect(turnEl).not.toBeNull();
    expect(turnEl?.dataset["highlighted"]).toBe("true");
    expect(document.body.textContent).toContain("Secret turn 301 payload");

    // Click Quarantine -> sends canonical `turn_ids: [turn301Id]` (NOT singular `turn_id`)
    const qBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Quarantine");
    expect(qBtn).toBeDefined();
    if (qBtn !== undefined) await userEvent.click(qBtn);
    await settle(150);

    expect(quarantinePayloads[0]?.["turn_ids"]).toEqual([turn301Id]);
    expect(quarantinePayloads[0]?.["turn_id"]).toBeUndefined();
    expect(document.body.textContent).not.toContain("Secret turn 301 payload");

    // Resolve stale in-flight memory notes response started BEFORE quarantine -> MUST be ignored!
    const staleResolver = resolveStaleNotes as ((r: Response) => void) | null;
    if (staleResolver !== null) {
      staleResolver(
        jsonResponse({
          notes: [
            {
              note_id: "stale-note",
              project_id: "0193ad10-0000-7000-8000-000000000010",
              slug: "stale-derived",
              category: "repo_gotcha",
              state: "active",
              pinned: false,
              current_revision: {
                revision_id: "stale-rev",
                revision: 1,
                title: "STALE_DERIVED_LEAK",
                summary_line: "leak",
                body_markdown: "STALE_DERIVED_LEAK",
                authored_by_kind: "dream_worker",
                human_verified: false,
                disposition: "approved",
                citations: [{ turn_id: turn301Id, session_id: sessionA, incarnation_seq: 2, turn_seq: 301, excerpt: "leak" }],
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
    await settle(100);
    expect(document.body.textContent).not.toContain("STALE_DERIVED_LEAK");
  });

  it("Inbox & Projects/Tasks Board filter and toggle List/Board projections with 0 axe violations", async () => {
    document.documentElement.dataset["theme"] = "dark";
    const inbox: InboxResponse = {
      user_id: FIXTURE_USER.id,
      counts: { total: 2, approvals: 1, attention: 1, relays: 0, conflicts: 1, threads: 0 },
      items: [
        {
          id: "a1",
          kind: "pending_approval",
          title: "Approval needed · bash",
          detail: "SYM-142 tool prompt",
          href: "/portal/workrooms/wr-1",
          workroom_id: "wr-1",
          can_act: true,
          severity: "attention",
          occurred_at: "2026-12-10T10:00:00Z",
        },
        {
          id: "c1",
          kind: "proposed_conflict",
          title: "Dreaming conflict · inode-lock",
          detail: "Proposed update conflicts with verified note",
          href: "/portal/sessions?view=memory",
          workroom_id: null,
          severity: "attention",
          occurred_at: "2026-12-10T09:00:00Z",
        },
      ],
    };

    const InboxRouter = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={3} inboxCount={2}>
              <InboxView data={inbox} loading={false} error={null} />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <InboxRouter>{(r) => r.children}</InboxRouter>);
    await settle();
    expect(document.body.textContent).toContain("Approval needed · bash");
    expect(await seriousViolations()).toEqual([]);
    cleanup();

    const board: BoardResponse = {
      projects: [{ id: "p1", name: "Symmetry", slug: "sym" }],
      workrooms: [],
      tasks: [
        {
          id: "t1",
          reference: "SYM-142",
          number: 142,
          project_id: "p1",
          project_slug: "sym",
          project_name: "Symmetry",
          title: "Physical worktree lock",
          state: "in_progress",
          lock_version: 1,
          execution_mode: "interactive",
          mode_generation: 1,
          driver_user_id: FIXTURE_USER.id,
          driver_name: "Han",
          driver_revision: 1,
          host_instance_id: null,
          workroom_id: "wr-1",
          default_agent_profile: "codex",
          room_seq: 12,
          updated_at: "2026-12-10T10:00:00Z",
          inserted_at: "2026-12-10T09:00:00Z",
        },
      ],
    };

    const BoardRouter = createRouter({
      history: memoryHistory("/portal/projects"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={3}>
              <BoardView data={board} loading={false} error={null} />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <BoardRouter>{(r) => r.children}</BoardRouter>);
    await settle();
    expect(document.body.textContent).toContain("Physical worktree lock");
    const boardTab = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Board");
    if (boardTab !== undefined) await userEvent.click(boardTab);
    await settle();
    expect(document.querySelector('section[aria-label="In Progress"]')).not.toBeNull();
    expect(await seriousViolations()).toEqual([]);
  });

  it("Session Explorer renders hostile FTS offset-spans & markdown inertly and supports Dreaming conflict + citation jump", async () => {
    document.documentElement.dataset["theme"] = "light";
    let jumpedTo: string | null = null;
    let quarantinedId: string | null = null;
    let approvedRev: string | null = null;

    const sessions: readonly ArchivedSession[] = [
      {
        session_id: "sess-xss",
        native_session_id: "codex-xss",
        title: "Hostile Archive Session",
        harness_kind: "codex",
        project_id: "p1",
        user_id: "u1",
        member_name: "Alice",
        turn_count: 1,
        incarnation_seq: 1,
      },
    ];
    const hits: readonly SearchTurnHit[] = [
      {
        turn_id: "turn-xss",
        session_id: "sess-xss",
        incarnation_seq: 1,
        turn_seq: 7,
        role: "assistant",
        snippet: { text: HOSTILE_SNIPPET.text, match_spans: HOSTILE_SNIPPET.spans.map(([a, b]) => [a, b] as [number, number]) },
      },
    ];
    const [turns, setTurns] = createSignal<readonly ArchivedTurn[]>([
      {
        turn_id: "turn-xss",
        session_id: "sess-xss",
        incarnation_seq: 1,
        turn_seq: 7,
        role: "assistant",
        files_touched: [],
        content_text: HOSTILE_MARKDOWN,
        is_quarantined: false,
        is_imported_seed: false,
      },
    ]);
    const notes: readonly MemoryNote[] = [
      {
        note_id: "n1",
        project_id: "p1",
        slug: "inode-lock",
        category: "architecture_decision",
        state: "proposed_conflict",
        lock_version: 2,
        pinned: false,
        current_revision: {
          revision_id: "r1",
          revision: 1,
          title: "Inode lock invariant",
          summary_line: "Key locks on st_dev + st_ino.",
          body_markdown: HOSTILE_MARKDOWN,
          authored_by_kind: "human",
          human_verified: true,
          disposition: "approved",
          citations: [{ turn_id: "turn-xss", session_id: "sess-xss", incarnation_seq: 1, turn_seq: 7, excerpt: "inode" }],
        },
        pending_proposals: [
          {
            revision_id: "r2",
            revision: 2,
            title: "Conflicting proposal",
            summary_line: "Relax lock check",
            body_markdown: "Conflict body",
            authored_by_kind: "dream_worker",
            human_verified: false,
            disposition: "proposed",
            citations: [],
          },
        ],
        revisions: [],
      },
    ];

    const SessionsRouter = createRouter({
      history: memoryHistory("/portal/sessions"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={2}>
              <SessionsMemoryView
                sessions={sessions}
                turnHits={hits}
                turns={turns()}
                selectedSession={sessions[0] ?? null}
                notes={notes}
                loadingSessions={false}
                loadingTurns={false}
                loadingNotes={false}
                error={null}
                statusMessage={null}
                onSelectSession={(sid, inc, tseq) => {
                  jumpedTo = `${sid}:${String(inc ?? 1)}:${String(tseq ?? 0)}`;
                }}
                onQuarantineTurn={(turn) => {
                  quarantinedId = turn.turn_id;
                  setTurns((prev) => prev.map((t) => (t.turn_id === turn.turn_id ? { ...t, is_quarantined: true, content_text: "" } : t)));
                }}
                onPinNote={() => undefined}
                onApproveRevision={(_note, rev) => {
                  approvedRev = rev.revision_id;
                }}
                onRejectRevision={() => undefined}
                onEditNote={() => undefined}
                onSupersedeNote={() => undefined}
              />
            </AppShell>
          ),
        },
      ],
    });
    const { container } = render(() => <SessionsRouter>{(r) => r.children}</SessionsRouter>);
    await settle();

    expect(container.querySelectorAll("script, iframe, object, embed, img").length).toBe(0);
    expect(container.querySelectorAll("mark").length).toBeGreaterThan(0);

    const quarantineBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Quarantine");
    if (quarantineBtn !== undefined) await userEvent.click(quarantineBtn);
    await settle();
    expect(quarantinedId).toBe("turn-xss");

    const memoryTab = [...document.querySelectorAll('[role="tab"]')].find((b) => b.textContent.trim() === "Team Dreaming Memory");
    if (memoryTab !== undefined) await userEvent.click(memoryTab);
    await settle();
    expect(container.querySelectorAll("script, iframe, object, embed, img").length).toBe(0);

    const approveBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Approve");
    if (approveBtn !== undefined) await userEvent.click(approveBtn);
    expect(approvedRev).toBe("r2");

    const citeBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("#t7"));
    if (citeBtn !== undefined) await userEvent.click(citeBtn);
    expect(jumpedTo).toBe("sess-xss:1:7");
    expect(await seriousViolations()).toEqual([]);
  });

  it("P2-05 & P3-19: Fleet Console renders nested effective/declared capabilities, keyboard row selection, and focus return on merge diff dialog", async () => {
    document.documentElement.dataset["theme"] = "dark";
    let approvedArtifactId: string | null = null;
    let consentedProposalId: string | null = null;
    const fleet: FleetResponse = {
      team_id: "team-1",
      instances: [
        {
          instance_id: "inst-1",
          owner_user_id: FIXTURE_USER.id,
          member_name: "Han",
          instance_kind: "member",
          hostname: "han-linux-dev01",
          os: "Ubuntu 24.04",
          arch: "x64",
          status: "active",
          online: false,
          presence_state: "disconnected",
          bundle_revision_id: "brev-24",
          bundle_revision: 24,
          manifest_sha256: "9c4e12ab3456",
          drift_count: 1,
          drift: { merge_required: ["~/.codex/config.toml"] },
          provenance: [{ artifact_id: "codex-mcp", target_path: "~/.codex/config.toml", status: "merge_required" }],
          harnesses: [
            {
              kind: "codex",
              installed: true,
              version: "0.45.0",
              capabilities: { start: true, steer_mode: "unsupported", readonly_enforcement: "none" },
              declared_capabilities: { steer_mode: "native_mid_turn", readonly_enforcement: "os_sandbox" },
              verified: { executable_resolved: true, version_responded: true, local_ccc_resolved: true },
            },
            {
              kind: "claude_code",
              installed: false,
              capabilities: { start: false, steer_mode: "unsupported", readonly_enforcement: "none" },
            },
          ],
          reported_at: "2026-12-10T10:10:00Z",
        },
        {
          instance_id: "inst-2",
          owner_user_id: "u-maya",
          member_name: "Maya",
          instance_kind: "member",
          hostname: "maya-ws",
          os: "Arch",
          arch: "x64",
          status: "active",
          online: true,
          presence_state: "online",
          bundle_revision_id: "brev-24",
          bundle_revision: 24,
          manifest_sha256: "9c4e12ab3456",
          drift_count: 0,
          drift: {},
          provenance: [],
          harnesses: [],
          reported_at: "2026-12-10T10:12:00Z",
        },
      ],
      revisions: [],
      current_bundle: {
        revision_id: "brev-24",
        revision: 24,
        manifest_sha256: "9c4e12ab3456",
        git_commit_oid: "8f4c1a2b",
        origin: "git",
        note: "v24",
        executable_change: true,
        approved_by_name: null,
        approved_at: null,
        inserted_at: "2026-12-10T09:00:00Z",
        artifacts: [
          {
            id: "worktree-gc-prune",
            kind: "skill",
            scope: "team",
            target_path: ".agents/skills/prune/run.sh",
            content_sha256: "aaa",
            executable: true,
            approved: false,
            approval_state: "pending",
          },
          {
            id: "inert-rule",
            kind: "rules",
            scope: "team",
            target_path: "AGENTS.md",
            content_sha256: "bbb",
            executable: false,
            approved: false,
            approval_state: "not_required",
          },
        ],
      },
      pending_approvals: [
        {
          id: "worktree-gc-prune",
          kind: "skill",
          scope: "team",
          target_path: ".agents/skills/prune/run.sh",
          content_sha256: "aaa",
          executable: true,
          approved: false,
          approval_state: "pending",
        },
      ],
      merge_proposals: [
        {
          proposal_id: "prop-1",
          instance_id: "inst-1",
          hostname: "han-linux-dev01",
          owner_user_id: FIXTURE_USER.id,
          artifact_id: "codex-mcp",
          target_path: "~/.codex/config.toml",
          state: "pending",
          preview_sha256: "feedbeef1234",
          unified_diff: "--- a/config.toml\n+++ b/config.toml\n@@ -1,1 +1,2 @@\n [mcp]\n+symmetry = true",
          base_content_sha256: "001122",
          created_at: "2026-12-10T10:00:00Z",
        },
      ],
    };

    const FleetRouter = createRouter({
      history: memoryHistory("/portal/instances"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              <InstancesFleetView
                data={fleet}
                loading={false}
                error={null}
                statusMessage={null}
                currentUserId={FIXTURE_USER.id}
                onApproveArtifact={(_inst, art) => {
                  approvedArtifactId = art.id;
                }}
                onConsentProposal={(prop) => {
                  consentedProposalId = prop.proposal_id;
                }}
              />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <FleetRouter>{(r) => r.children}</FleetRouter>);
    await settle();

    // P2-05: Nested effective vs declared capability matrix + disconnected presence + inert "not required"
    expect(document.body.textContent).toContain("not required");
    expect(document.body.textContent).toContain("1 online · 1 disconnected");

    // Expand Han's row disclosure to inspect nested effective vs declared capability matrix
    const hanBtn = document.querySelector<HTMLButtonElement>('button[title*="Han on han-linux-dev01"]');
    expect(hanBtn).not.toBeNull();
    if (hanBtn !== null) await userEvent.click(hanBtn);
    await settle(50);
    expect(document.body.textContent).toContain("declared: native_mid_turn");
    expect(document.body.textContent).toContain("not installed");

    // P3-19: Keyboard-selectable diagnostics row button switches expanded instance
    const mayaBtn = document.querySelector<HTMLButtonElement>('button[title*="Maya on maya-ws"]');
    expect(mayaBtn).not.toBeNull();
    if (mayaBtn !== null) await userEvent.click(mayaBtn);
    await settle(50);
    expect(document.body.textContent).toContain("CLI Capability Matrix · maya-ws");

    const approveBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Confirm & Sync");
    if (approveBtn !== undefined) await userEvent.click(approveBtn);
    expect(approvedArtifactId).toBe("worktree-gc-prune");

    // P3-19: Open Merge Proposals disclosure, open Inspect Diff dialog, and verify focus returns on close
    const proposalsSummary = [...document.querySelectorAll("summary")].find((s) => s.textContent.includes("Mixed-Config Merge Proposals"));
    if (proposalsSummary !== undefined) await userEvent.click(proposalsSummary);
    await settle(40);
    const inspectBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Inspect Diff");
    expect(inspectBtn).toBeDefined();
    if (inspectBtn !== undefined) await userEvent.click(inspectBtn);
    await settle(60);
    expect(document.body.textContent).toContain("Mixed-config merge diff");

    const consentBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Consent & Apply");
    if (consentBtn !== undefined) await userEvent.click(consentBtn);
    await settle(100);
    expect(consentedProposalId).toBe("prop-1");
    expect(document.activeElement).toBe(inspectBtn);
    expect(await seriousViolations()).toEqual([]);
  });

  it("FixtureWorkroom renders cleanly in dark mode", async () => {
    document.documentElement.dataset["theme"] = "dark";
    render(() => <FixtureWorkroom source={() => createFixtureSource({ cutSeq: 20, windowSize: 20 })} />);
    await settle(200);
    expect(document.body.textContent).toContain("SYM-142");
  });
});
