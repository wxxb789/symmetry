import type { JSX } from "@solidjs/web";
import { cleanup, render } from "@solidjs/testing-library";
import { createRouter, memoryHistory } from "@solidjs/router";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "./styles/app.css";
import BoardPage from "./board/board-page.tsx";
import { writePreference } from "./lib/persist.ts";
import type { ArchivedSession, ArchivedTurn, BoardTask, MemoryNote, MemoryRevision } from "./lib/portal-schemas.ts";
import { resetArchiveInvalidationBusForTests } from "./sessions/archive-invalidation.ts";
import SessionsPage from "./sessions/sessions-page.tsx";
import { SessionsMemoryView } from "./sessions/sessions-view.tsx";
import { AppShell } from "./shell/app-shell.tsx";
import { FIXTURE_USER } from "./workroom/fixture-workroom.tsx";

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

function makeTask(idx: number, overrides: Partial<BoardTask> = {}): BoardTask {
  return {
    id: `0193ad10-0000-7000-8000-${String(idx).padStart(12, "0")}`,
    number: idx,
    project_id: "0193ad10-0000-7000-8000-000000000001",
    project_slug: "sym",
    project_name: "Symmetry",
    reference: `SYM-${String(idx)}`,
    title: `Board Task ${String(idx)}`,
    state: "open",
    execution_mode: "interactive",
    mode_generation: 1,
    driver_user_id: null,
    driver_name: null,
    driver_revision: 1,
    host_instance_id: null,
    default_agent_profile: "codex",
    workroom_id: `0193ad10-0000-7000-8000-${String(1000 + idx).padStart(12, "0")}`,
    room_seq: idx,
    lock_version: 1,
    inserted_at: "2026-12-10T10:00:00Z",
    updated_at: "2026-12-10T10:00:00Z",
    ...overrides,
  };
}

afterEach(() => {
  cleanup();
  localStorage.clear();
  resetArchiveInvalidationBusForTests();
  vi.restoreAllMocks();
});

describe("Goal 0016 Stage 3 Round 4 browser verifications", () => {
  it("P2-07: failed filter-B initial fetch hides filter-A Load more, and stale reconciliation GET does not overwrite newer move ACK", async () => {
    document.documentElement.dataset["theme"] = "light";
    const task1 = makeTask(1, { state: "open", lock_version: 1 });
    const task2 = makeTask(2, { state: "open", lock_version: 1 });

    const seenBoardUrls: string[] = [];
    const staleReconcile = Promise.withResolvers<Response>();
    let boardCalls = 0;

    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.startsWith("/portal/api/board")) {
        seenBoardUrls.push(url);
        boardCalls += 1;
        // Filter B initial load fails
        if (url.includes("state=blocked")) {
          return Promise.resolve(jsonResponse({ error: "db_timeout" }, 503));
        }
        // Silent reconciliation GET triggered by task1 failure resolves AFTER task2 ACK with STALE v1!
        if (boardCalls === 2) {
          return staleReconcile.promise;
        }
        return Promise.resolve(
          jsonResponse({
            projects: [{ id: task1.project_id, slug: "sym", name: "Symmetry" }],
            tasks: [task1, task2],
            workrooms: [],
            has_more: true,
            next_cursor: "cursor-filter-A",
          }),
        );
      }
      if (url.includes(`/portal/api/tasks/${task1.id}/state`) && method === "PUT") {
        return Promise.resolve(jsonResponse({ error: "conflict" }, 409));
      }
      if (url.includes(`/portal/api/tasks/${task2.id}/state`) && method === "PUT") {
        return Promise.resolve(jsonResponse({ state: "done", lock_version: 2 }, 200));
      }
      return Promise.resolve(jsonResponse({}));
    });

    const history = memoryHistory("/portal/projects");
    const Router = createRouter({
      history,
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              {p.children}
            </AppShell>
          ),
          children: [{ path: "/projects", component: () => <BoardPage /> }],
        },
      ],
    });

    const view = render(() => <Router>{(r) => r.children}</Router>);
    await settle(160);

    // Initially Load more is visible for filter A
    expect(view.queryByRole("button", { name: "Load more tasks" })).not.toBeNull();

    // 1) Stale reconciliation GET race: task1 move rejects -> starts silent GET (deferred);
    //    task2 move succeeds -> ACK v2 state="done"; THEN stale silent GET returns task2 v1 state="open".
    const pickOption = async (combo: HTMLElement, optionLabel: string): Promise<void> => {
      await userEvent.click(combo);
      await settle(40);
      await userEvent.click(view.getByRole("option", { name: optionLabel }));
      await settle(80);
    };
    const selects = view.getAllByRole("combobox", { name: /State for SYM-/i });
    const select0 = selects[0];
    const select1 = selects[1];
    expect(select0).toBeDefined();
    expect(select1).toBeDefined();
    if (select0 !== undefined) await pickOption(select0, "In Progress");
    if (select1 !== undefined) await pickOption(select1, "Done");
    expect(view.getByRole("combobox", { name: /State for SYM-2/i }).dataset["value"]).toBe("done");

    staleReconcile.resolve(
      jsonResponse({
        projects: [{ id: task1.project_id, slug: "sym", name: "Symmetry" }],
        tasks: [task1, { ...task2, state: "open", lock_version: 1 }],
        workrooms: [],
        has_more: true,
        next_cursor: "cursor-filter-A",
      }),
    );
    await settle(140);
    // Newer acknowledged task2 ("done", v2) MUST survive the stale reconciliation GET!
    expect(view.getByRole("combobox", { name: /State for SYM-2/i }).dataset["value"]).toBe("done");

    // 2) Switch to filter B (state=blocked), whose initial GET fails 503 -> Load more MUST hide
    //    and filter-A's cursor MUST never be submitted under state=blocked!
    const stateFilter = view.getByRole("combobox", { name: "Filter by state" });
    await pickOption(stateFilter, "Blocked");
    await settle(160);
    expect(view.queryByRole("button", { name: "Load more tasks" })).toBeNull();
    expect(seenBoardUrls.some((u) => u.includes("state=blocked") && u.includes("cursor=cursor-filter-A"))).toBe(false);
  });

  it("P2-08: paged history proposal can be inspected (body + citations) and refreshes immediately from proposed to approved", async () => {
    document.documentElement.dataset["theme"] = "light";
    const noteId = "0193ad10-0000-7000-8000-00000000d801";
    const revOldId = "0193ad10-0000-7000-8000-00000000d802";
    const citedSessionId = "0193ad10-0000-7000-8000-00000000d899";
    const citedTurnId = "0193ad10-0000-7000-8000-00000000d898";
    let approved = false;

    const makeNote = (): MemoryNote => ({
      note_id: noteId,
      project_id: "0193ad10-0000-7000-8000-000000000001",
      slug: "pg-advisory-ordering",
      category: "architecture",
      state: approved ? "active" : "proposed_conflict",
      pinned: false,
      lock_version: approved ? 2 : 1,
      updated_at: "2026-12-10T10:00:00Z",
      current_revision: {
        revision_id: "0193ad10-0000-7000-8000-00000000d800",
        revision: 1,
        title: "PG ordering baseline",
        summary_line: "Current baseline",
        body_markdown: "Current body",
        authored_by_kind: "human",
        human_verified: true,
        disposition: "approved",
        citations: [],
        inserted_at: "2026-12-09T10:00:00Z",
      },
      pending_proposals: [],
      revisions: [],
      revision_count: 8,
    });

    const makePagedRev = (): MemoryRevision => ({
      revision_id: revOldId,
      revision: 6,
      title: "Older paged proposal",
      summary_line: "Paged summary evidence",
      body_markdown: "Detailed evidence body for older proposal #6.",
      authored_by_kind: "dreamer",
      human_verified: false,
      disposition: approved ? "approved" : "proposed",
      citations: [
        {
          turn_id: citedTurnId,
          session_id: citedSessionId,
          incarnation_seq: 1,
          turn_seq: 14,
          excerpt: "Advisory lock proof",
        },
      ],
      inserted_at: "2026-12-10T09:00:00Z",
    });

    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.startsWith("/portal/api/archive/memory-notes") && url.includes("/revisions")) {
        return Promise.resolve(jsonResponse({ note_id: noteId, revisions: [makePagedRev()], has_more: false, next_cursor: null }));
      }
      if (url.includes(`/api/v2/archive/memory-revisions/${revOldId}/approve`) && method === "POST") {
        approved = true;
        return Promise.resolve(jsonResponse({ ok: true }));
      }
      if (url.startsWith("/portal/api/archive/memory-notes")) {
        return Promise.resolve(jsonResponse({ notes: [makeNote()], has_more: false, next_cursor: null }));
      }
      if (url.startsWith("/portal/api/archive/sessions")) {
        return Promise.resolve(jsonResponse({ sessions: [], turn_hits: [], has_more: false, next_cursor: null }));
      }
      if (url.startsWith("/portal/api/board") || url.startsWith("/portal/api/team")) {
        return Promise.resolve(jsonResponse({ projects: [], tasks: [], members: [] }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    const history = memoryHistory("/portal/sessions?view=memory");
    const Router = createRouter({
      history,
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              {p.children}
            </AppShell>
          ),
          children: [{ path: "/sessions", component: SessionsPage }],
        },
      ],
    });

    const view = render(() => <Router>{(r) => r.children}</Router>);
    await settle(160);

    await userEvent.click(view.getByRole("button", { name: /^Actions for /i }));
    await settle(60);
    await userEvent.click(view.getByRole("button", { name: /History \(8\)/i }));
    await settle(120);
    expect(view.container.textContent).toContain("rev 6 · dreamer · proposed · Older paged proposal");

    // Expand & inspect body and citation BEFORE deciding
    await userEvent.click(view.getByRole("button", { name: "Inspect" }));
    await settle(80);
    expect(view.container.textContent).toContain("Detailed evidence body for older proposal #6.");
    expect(view.container.textContent).toContain("0193ad10 · inc 1 · #14");

    // Approve directly from paged history -> disposition immediately updates to `approved` and Approve disappears!
    await userEvent.click(view.getByRole("button", { name: "Approve" }));
    await settle(160);
    expect(view.container.textContent).toContain("rev 6 · dreamer · approved · Older paged proposal");
    expect(view.queryByRole("button", { name: "Approve" })).toBeNull();
  });

  it("P2-09: Board page-2 remount triggers bounded catch-up paging to restore scroll offset, and same-session transcript refresh restores reader scroll", async () => {
    document.documentElement.dataset["theme"] = "light";

    // Part A: BoardPage remount with saved scroll offset beyond page 1 auto-pages page 2 and restores offset
    const page1 = Array.from({ length: 12 }, (_, i) => makeTask(i + 1));
    const page2 = Array.from({ length: 24 }, (_, i) => makeTask(13 + i));
    const projectId = page1[0]?.project_id ?? "0193ad10-0000-7000-8000-000000000001";
    writePreference("scroll:route:board", "720");

    let requestedPage2 = false;
    vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.startsWith("/portal/api/board")) {
        if (url.includes("cursor=page-2")) {
          requestedPage2 = true;
          return Promise.resolve(
            jsonResponse({
              projects: [{ id: projectId, slug: "sym", name: "Symmetry" }],
              tasks: page2,
              workrooms: [],
              has_more: false,
              next_cursor: null,
            }),
          );
        }
        return Promise.resolve(
          jsonResponse({
            projects: [{ id: projectId, slug: "sym", name: "Symmetry" }],
            tasks: page1,
            workrooms: [],
            has_more: true,
            next_cursor: "page-2",
          }),
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const boardHost = document.createElement("div");
    boardHost.style.height = "420px";
    boardHost.style.display = "flex";
    boardHost.style.flexDirection = "column";
    document.body.appendChild(boardHost);

    const history = memoryHistory("/portal/projects");
    const Router = createRouter({
      history,
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => (
            <div class="flex h-[420px] min-h-0 flex-col">{p.children}</div>
          ),
          children: [{ path: "/projects", component: () => <BoardPage /> }],
        },
      ],
    });
    const boardView = render(() => <Router>{(r) => r.children}</Router>, { container: boardHost });
    await settle(300);

    expect(requestedPage2).toBe(true);
    const boardScroller = boardHost.querySelector<HTMLElement>(".overflow-y-auto");
    expect(boardScroller).not.toBeNull();
    expect(boardScroller?.scrollTop ?? 0).toBeGreaterThanOrEqual(700);
    boardView.unmount();
    boardHost.remove();

    // Part B: Same-session transcript refresh restores reader scrollTop once loadingTurns returns false
    const sess: ArchivedSession = {
      session_id: "0193ad10-0000-7000-8000-00000000e901",
      project_id: "0193ad10-0000-7000-8000-000000000001",
      user_id: FIXTURE_USER.id,
      native_session_id: "nat-e901",
      incarnation_seq: 1,
      harness_kind: "codex",
      title: "Refreshable Session",
      turn_count: 40,
      last_activity_at: "2026-12-10T10:00:00Z",
    };
    const turns: ArchivedTurn[] = Array.from({ length: 40 }, (_, i) => ({
      turn_id: `0193ad10-0000-7000-8000-${String(9000 + i).padStart(12, "0")}`,
      session_id: sess.session_id,
      incarnation_seq: 1,
      turn_seq: i + 1,
      role: i % 2 === 0 ? "user" : "assistant",
      files_touched: [],
      content_text: `Turn ${String(i + 1)} detailed transcript content for scroll verification.\n\nSecond paragraph line.`,
      is_quarantined: false,
      is_imported_seed: false,
    }));

    const [loadingTurns, setLoadingTurns] = createSignal(false);
    const readerHost = document.createElement("div");
    readerHost.style.height = "420px";
    readerHost.style.display = "flex";
    readerHost.style.flexDirection = "column";
    document.body.appendChild(readerHost);

    const sessHistory = memoryHistory(`/portal/archive/${sess.session_id}`);
    const SessRouter = createRouter({
      history: sessHistory,
      base: "/portal",
      routes: [
        {
          path: "/archive/:sessionId",
          component: () => (
            <div class="flex h-[420px] min-h-0 flex-1">
              <SessionsMemoryView
                sessions={[sess]}
                turnHits={[]}
                turns={turns}
                selectedSession={sess}
                notes={[]}
                loadingSessions={false}
                loadingTurns={loadingTurns()}
                loadingNotes={false}
                error={null}
                statusMessage={null}
                onSelectSession={() => undefined}
                onQuarantineTurn={() => undefined}
                onPinNote={() => true}
                onApproveRevision={() => true}
                onRejectRevision={() => true}
                onEditNote={() => true}
                onSupersedeNote={() => true}
              />
            </div>
          ),
        },
      ],
    });
    const sessView = render(() => <SessRouter>{(r) => r.children}</SessRouter>, { container: readerHost });
    await settle(160);

    const scrollers = Array.from(readerHost.querySelectorAll<HTMLElement>(".overflow-y-auto"));
    const readerScroller = scrollers.at(-1);
    expect(readerScroller).toBeDefined();
    if (readerScroller !== undefined) {
      readerScroller.scrollTop = 480;
      readerScroller.dispatchEvent(new Event("scroll"));
      await settle(80);
      expect(readerScroller.scrollTop).toBeGreaterThanOrEqual(450);

      // Simulate same-session refresh: loadingTurns toggles true -> false
      setLoadingTurns(true);
      await settle(80);
      readerScroller.scrollTop = 0;
      setLoadingTurns(false);
      await settle(160);
      expect(readerScroller.scrollTop).toBeGreaterThanOrEqual(450);
    }
    sessView.unmount();
    readerHost.remove();
  });
});
