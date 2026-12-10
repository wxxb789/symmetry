import type { JSX } from "@solidjs/web";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { createRouter, memoryHistory } from "@solidjs/router";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import "./styles/app.css";
import BoardPage from "./board/board-page.tsx";
import type { ArchivedSession, ArchivedTurn, BoardTask, MemoryNote, MemoryRevision } from "./lib/portal-schemas.ts";
import { resetArchiveInvalidationBusForTests } from "./sessions/archive-invalidation.ts";
import { DreamingMemoryView, type LoadedRevisionsPage } from "./sessions/dreaming-memory.tsx";
import SessionsPage from "./sessions/sessions-page.tsx";
import { FIXTURE_USER } from "./workroom/fixture-workroom.tsx";

async function settle(ms = 120): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), { status, headers: { "content-type": "application/json" } });
}

const urlOf = (input: RequestInfo | URL): string => (typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);

const PROJECT_ID = "0193ad10-0000-7000-8000-000000000001";

function makeTask(idx: number, overrides: Partial<BoardTask> = {}): BoardTask {
  return {
    id: `0193ad10-0000-7000-8000-${String(idx).padStart(12, "0")}`,
    number: idx,
    project_id: PROJECT_ID,
    project_slug: "sym",
    project_name: "Symmetry",
    reference: `SYM-${String(idx)}`,
    title: `Board Task ${String(idx)}`,
    state: "open",
    execution_mode: "co_working",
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

const boardPage = (tasks: readonly BoardTask[], nextCursor: string | null): Response =>
  jsonResponse({
    projects: [{ id: PROJECT_ID, slug: "sym", name: "Symmetry" }],
    tasks,
    workrooms: [],
    has_more: nextCursor !== null,
    next_cursor: nextCursor,
  });

function renderBoard(): void {
  const Router = createRouter({
    history: memoryHistory("/portal/projects"),
    base: "/portal",
    routes: [{ path: "/projects", component: () => <BoardPage /> }],
  });
  render(() => <Router>{(r) => r.children}</Router>);
}

const stateSelect = (ref: string): HTMLSelectElement | null =>
  screen.queryByRole<HTMLSelectElement>("combobox", { name: new RegExp(`State for ${ref}$`) });

function makeRevision(disposition: string): MemoryRevision {
  return {
    revision_id: "0193ad10-0000-7000-8000-00000000f802",
    revision: 6,
    title: "Older paged proposal",
    summary_line: "Paged summary",
    body_markdown: "Proposal body.",
    authored_by_kind: "dreamer",
    human_verified: false,
    disposition,
    citations: [],
    inserted_at: "2026-12-10T09:00:00Z",
  };
}

function makeNote(pending: readonly MemoryRevision[]): MemoryNote {
  return {
    note_id: "0193ad10-0000-7000-8000-00000000f801",
    project_id: PROJECT_ID,
    slug: "pg-advisory-ordering",
    category: "architecture",
    state: pending.length > 0 ? "proposed_conflict" : "active",
    pinned: false,
    lock_version: 1,
    updated_at: "2026-12-10T10:00:00Z",
    current_revision: null,
    pending_proposals: [...pending],
    revisions: [],
    revision_count: 8,
  };
}

function renderDreaming(note: MemoryNote, onLoadRevisions: () => Promise<LoadedRevisionsPage | null>): void {
  render(() => (
    <DreamingMemoryView
      notes={[note]}
      loading={false}
      selectedNoteId={null}
      statusMessage={null}
      onOpenCitation={() => undefined}
      onPin={() => true}
      onApprove={() => true}
      onReject={() => true}
      onEdit={() => true}
      onSupersede={() => true}
      onLoadRevisions={onLoadRevisions}
    />
  ));
}

const page = (disposition: string): LoadedRevisionsPage => ({ revisions: [makeRevision(disposition)], hasMore: false, nextCursor: null });

afterEach(() => {
  cleanup();
  localStorage.clear();
  resetArchiveInvalidationBusForTests();
  vi.restoreAllMocks();
});

describe("Goal 0016 Stage 3 Round 5 browser verifications", () => {
  it("P2-07: a stale reconciliation page that omits page-2 task Y keeps Y's newer acknowledged move", async () => {
    document.documentElement.dataset["theme"] = "light";
    const taskX = makeTask(1);
    const taskA = makeTask(2);
    const taskY = makeTask(3);
    const staleReconcile = Promise.withResolvers<Response>();
    let unfiltered = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const url = urlOf(input);
      if (url.startsWith("/portal/api/board")) {
        if (url.includes("cursor=page-2")) return Promise.resolve(boardPage([taskY], null));
        unfiltered += 1;
        return unfiltered === 1 ? Promise.resolve(boardPage([taskX, taskA], "page-2")) : staleReconcile.promise;
      }
      if (url.includes(`/portal/api/tasks/${taskX.id}/state`) && init?.method === "PUT") return Promise.resolve(jsonResponse({ error: "conflict" }, 409));
      if (url.includes(`/portal/api/tasks/${taskY.id}/state`) && init?.method === "PUT") {
        return Promise.resolve(jsonResponse({ state: "done", lock_version: 2 }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    renderBoard();
    await settle(160);
    await userEvent.click(screen.getByRole("button", { name: "Load more tasks" }));
    await settle(120);
    const selectX = stateSelect("SYM-1");
    const selectY = stateSelect("SYM-3");
    expect(selectY).not.toBeNull();
    // X is rejected -> silent reconciliation GET starts (held); Y's move is then acknowledged.
    if (selectX !== null) await userEvent.selectOptions(selectX, "in_progress");
    await settle(80);
    if (selectY !== null) await userEvent.selectOptions(selectY, "done");
    await settle(80);

    // The stale first page was captured before Y's move and omits Y entirely.
    staleReconcile.resolve(boardPage([taskX, taskA], "page-2"));
    await settle(140);
    expect(stateSelect("SYM-3")?.value).toBe("done");
    expect(stateSelect("SYM-1")?.value).toBe("open");
  });

  it("P2-07: an in-flight v2 move ACK never overwrites a v3 row already installed by same-filter readback", async () => {
    document.documentElement.dataset["theme"] = "light";
    const taskX = makeTask(1);
    const taskY = makeTask(2);
    const moveY = Promise.withResolvers<Response>();
    let unfiltered = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const url = urlOf(input);
      if (url.startsWith("/portal/api/board")) {
        unfiltered += 1;
        // The reconciliation readback already sees Y at v3 (a later commit by another member).
        const tasks = unfiltered === 1 ? [taskX, taskY] : [taskX, makeTask(2, { state: "done", lock_version: 3 })];
        return Promise.resolve(boardPage(tasks, null));
      }
      if (url.includes(`/portal/api/tasks/${taskX.id}/state`) && init?.method === "PUT") return Promise.resolve(jsonResponse({ error: "conflict" }, 409));
      if (url.includes(`/portal/api/tasks/${taskY.id}/state`) && init?.method === "PUT") return moveY.promise;
      return Promise.resolve(jsonResponse({}));
    });

    renderBoard();
    await settle(160);
    const selectY = stateSelect("SYM-2");
    const selectX = stateSelect("SYM-1");
    if (selectY !== null) await userEvent.selectOptions(selectY, "in_progress");
    await settle(60);
    if (selectX !== null) await userEvent.selectOptions(selectX, "blocked");
    await settle(140);
    expect(stateSelect("SYM-2")?.value).toBe("done");

    moveY.resolve(jsonResponse({ state: "in_progress", lock_version: 2 }));
    await settle(120);
    expect(stateSelect("SYM-2")?.value).toBe("done");
  });

  it("P2-08: a failed history readback after Approve leaves the decided revision non-actionable", async () => {
    document.documentElement.dataset["theme"] = "light";
    let calls = 0;
    renderDreaming(makeNote([]), () => {
      calls += 1;
      return Promise.resolve(calls === 1 ? page("proposed") : null);
    });
    await settle(60);
    await userEvent.click(screen.getByRole("button", { name: /History \(8\)/ }));
    await settle(80);
    expect(document.body.textContent).toContain("rev 6 · dreamer · proposed · Older paged proposal");

    await userEvent.click(screen.getByRole("button", { name: "Approve" }));
    await settle(120);
    expect(calls).toBe(2);
    expect(document.body.textContent).toContain("rev 6 · dreamer · approved · Older paged proposal");
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  });

  it("P2-08: a first history load in flight during an inline Approve is discarded", async () => {
    document.documentElement.dataset["theme"] = "light";
    const firstLoad = Promise.withResolvers<LoadedRevisionsPage | null>();
    let calls = 0;
    renderDreaming(makeNote([makeRevision("proposed")]), () => {
      calls += 1;
      return calls === 1 ? firstLoad.promise : Promise.resolve(page("approved"));
    });
    await settle(60);
    await userEvent.click(screen.getByRole("button", { name: /History \(8\)/ }));
    await settle(60);
    expect(document.body.textContent).toContain("Loading revision history…");

    // The inline conflict control decides the proposal while the first history read is pending.
    await userEvent.click(screen.getByRole("button", { name: "Approve" }));
    await settle(80);
    expect(calls).toBe(2);
    firstLoad.resolve(page("proposed"));
    await settle(80);
    expect(document.body.textContent).toContain("rev 6 · dreamer · approved · Older paged proposal");
    expect(document.body.textContent).not.toContain("· proposed ·");
  });

  it("P2-09: a same-session refresh re-centers on the appended page-2 turn with around_turn and restores its viewport", async () => {
    document.documentElement.dataset["theme"] = "light";
    const sess: ArchivedSession = {
      session_id: "0193ad10-0000-7000-8000-00000000f901",
      project_id: PROJECT_ID,
      user_id: FIXTURE_USER.id,
      native_session_id: "nat-f901",
      incarnation_seq: 1,
      harness_kind: "codex",
      title: "Paged Session",
      turn_count: 40,
      last_activity_at: "2026-12-10T10:00:00Z",
    };
    const turn = (seq: number): ArchivedTurn => ({
      turn_id: `0193ad10-0000-7000-8000-${String(9000 + seq).padStart(12, "0")}`,
      session_id: sess.session_id,
      incarnation_seq: 1,
      turn_seq: seq,
      role: seq % 2 === 0 ? "assistant" : "user",
      files_touched: [],
      content_text: `Turn ${String(seq)} transcript content.\n\nSecond paragraph line.`,
      is_quarantined: false,
      is_imported_seed: false,
    });
    const range = (from: number, to: number): ArchivedTurn[] => Array.from({ length: to - from + 1 }, (_, i) => turn(from + i));
    const aroundRequests: number[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
      const url = urlOf(input);
      if (url.startsWith("/portal/api/archive/sessions?")) {
        return Promise.resolve(jsonResponse({ mode: "browse", query: "", sessions: [sess], turn_hits: [], has_more: false, next_cursor: null }));
      }
      if (url.includes(`/portal/api/archive/sessions/${sess.session_id}/turns`)) {
        const params = new URL(url, "http://localhost").searchParams;
        const around = Number(params.get("around_turn"));
        if (around > 0) {
          aroundRequests.push(around);
          return Promise.resolve(jsonResponse({ session: sess, turns: range(around - 10, Math.min(40, around + 9)), has_older: true, has_newer: true }));
        }
        if (params.get("after_turn") === "20") return Promise.resolve(jsonResponse({ session: sess, turns: range(21, 40), has_older: false, has_newer: false }));
        return Promise.resolve(jsonResponse({ session: sess, turns: range(1, 20), has_older: false, has_newer: true }));
      }
      if (url.startsWith("/api/v2/archive/quarantine")) return Promise.resolve(jsonResponse({ quarantined_turns: 1, turn_ids: [turn(30).turn_id], redacted_revisions: [] }));
      if (url.startsWith("/portal/api/archive/memory-notes")) return Promise.resolve(jsonResponse({ notes: [], has_more: false, next_cursor: null }));
      return Promise.resolve(jsonResponse({}));
    });

    const host = document.createElement("div");
    host.style.height = "480px";
    host.style.display = "flex";
    document.body.appendChild(host);
    const Router = createRouter({
      history: memoryHistory(`/portal/archive/${sess.session_id}?incarnation=1`),
      base: "/portal",
      routes: [
        {
          path: "/",
          component: (p: { readonly children?: JSX.Element }) => <div class="flex h-[480px] min-h-0 flex-1">{p.children}</div>,
          children: [{ path: "/archive/:sessionId", component: SessionsPage }],
        },
      ],
    });
    const view = render(() => <Router>{(r) => r.children}</Router>, { container: host });
    await settle(200);

    await userEvent.click(view.getByRole("button", { name: "Load later turns" }));
    await settle(160);
    const reader = host.querySelector<HTMLElement>("section[aria-label='Memory and transcript reader'] .overflow-y-auto");
    const turn30 = (): HTMLElement | null => host.querySelector<HTMLElement>("#turn-30");
    expect(reader).not.toBeNull();
    expect(turn30()).not.toBeNull();
    if (reader === null) return;
    const offsetOf30 = (): number => (turn30()?.getBoundingClientRect().top ?? Number.NaN) - reader.getBoundingClientRect().top;

    // Scroll the reader so page-2 turn 30 sits 12px below the reader top.
    reader.scrollTop += offsetOf30() - 12;
    reader.dispatchEvent(new Event("scroll"));
    await settle(80);
    expect(Math.abs(offsetOf30() - 12)).toBeLessThanOrEqual(2);

    // Quarantining turn 30 commits and triggers the same-session refresh.
    const quarantine = turn30()?.querySelector<HTMLButtonElement>("button");
    expect(quarantine?.textContent).toBe("Quarantine");
    if (quarantine != null) await userEvent.click(quarantine);
    await settle(240);

    expect(aroundRequests).toEqual([30]);
    expect(host.querySelector("#turn-1")).toBeNull();
    expect(turn30()).not.toBeNull();
    expect(Math.abs(offsetOf30() - 12)).toBeLessThanOrEqual(2);
    view.unmount();
    host.remove();
  });
});
