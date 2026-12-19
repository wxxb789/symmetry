import type { JSX } from "@solidjs/web";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { createRouter, memoryHistory, type MemoryHistoryAdapter } from "@solidjs/router";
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
import { WorkroomChannel } from "./lib/workroom-channel.ts";
import { createWorkroomView, type WorkroomView } from "./lib/workroom-store.ts";
import { Inspector } from "./workroom/inspector.tsx";
import type { WorkroomSource } from "./workroom/source.ts";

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

const stateSelect = (ref: string): HTMLElement | null =>
  screen.queryByRole("combobox", { name: new RegExp(`State for ${ref}$`) });

async function pickState(ref: string, label: string): Promise<void> {
  const combo = stateSelect(ref);
  expect(combo).not.toBeNull();
  if (combo === null) return;
  await userEvent.click(combo);
  await settle(40);
  await userEvent.click(screen.getByRole("option", { name: label }));
  await settle(80);
}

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

const ARCHIVE_SESSION: ArchivedSession = {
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

const archiveTurn = (seq: number): ArchivedTurn => ({
  turn_id: `0193ad10-0000-7000-8000-${String(9000 + seq).padStart(12, "0")}`,
  session_id: ARCHIVE_SESSION.session_id,
  incarnation_seq: 1,
  turn_seq: seq,
  role: seq % 2 === 0 ? "assistant" : "user",
  files_touched: [],
  content_text: `Turn ${String(seq)} transcript content.\n\nSecond paragraph line.`,
  is_quarantined: false,
  is_imported_seed: false,
});

const turnRange = (from: number, to: number): ArchivedTurn[] => Array.from({ length: to - from + 1 }, (_, i) => archiveTurn(from + i));

/** 40-turn archive fixture: page 1 is turns 1–20, `after_turn=20` is 21–40, `around_turn=N` is N-10..N+9. */
function mockArchiveFetch(aroundRequests: number[]): void {
  const sess = ARCHIVE_SESSION;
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
        const turns = turnRange(around - 10, Math.min(40, around + 9));
        return Promise.resolve(jsonResponse({ session: sess, turns, has_older: true, has_newer: around + 9 < 40 }));
      }
      if (params.get("after_turn") === "20") return Promise.resolve(jsonResponse({ session: sess, turns: turnRange(21, 40), has_older: false, has_newer: false }));
      return Promise.resolve(jsonResponse({ session: sess, turns: turnRange(1, 20), has_older: false, has_newer: true }));
    }
    if (url.startsWith("/api/v2/archive/quarantine")) return Promise.resolve(jsonResponse({ quarantined_turns: 1, turn_ids: [archiveTurn(30).turn_id], redacted_revisions: [] }));
    if (url.startsWith("/portal/api/archive/memory-notes")) return Promise.resolve(jsonResponse({ notes: [], has_more: false, next_cursor: null }));
    return Promise.resolve(jsonResponse({}));
  });
}

function renderArchive(initial: string): { readonly host: HTMLElement; readonly history: MemoryHistoryAdapter; readonly unmount: () => void } {
  const host = document.createElement("div");
  host.style.height = "480px";
  host.style.display = "flex";
  document.body.appendChild(host);
  const history = memoryHistory(initial);
  const Router = createRouter({
    history,
    base: "/portal",
    routes: [
      {
        path: "/",
        component: (p: { readonly children?: JSX.Element }) => <div class="flex h-[480px] min-h-0 flex-1">{p.children}</div>,
        children: [{ path: "/archive/:sessionId", component: SessionsPage }],
      },
    ],
  });
  const { unmount } = render(() => <Router>{(r) => r.children}</Router>, { container: host });
  return { host, history, unmount };
}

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
    if (selectX !== null) await pickState("SYM-1", "In Progress");
    if (selectY !== null) await pickState("SYM-3", "Done");

    // The stale first page was captured before Y's move and omits Y entirely.
    staleReconcile.resolve(boardPage([taskX, taskA], "page-2"));
    await settle(140);
    expect(stateSelect("SYM-3")?.dataset["value"]).toBe("done");
    expect(stateSelect("SYM-1")?.dataset["value"]).toBe("open");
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
    await pickState("SYM-2", "In Progress");
    await pickState("SYM-1", "Blocked");
    await settle(80);
    expect(stateSelect("SYM-2")?.dataset["value"]).toBe("done");

    moveY.resolve(jsonResponse({ state: "in_progress", lock_version: 2 }));
    await settle(120);
    expect(stateSelect("SYM-2")?.dataset["value"]).toBe("done");
  });

  it("P2-08: a failed history readback after Approve leaves the decided revision non-actionable", async () => {
    document.documentElement.dataset["theme"] = "light";
    let calls = 0;
    renderDreaming(makeNote([]), () => {
      calls += 1;
      return Promise.resolve(calls === 1 ? page("proposed") : null);
    });
    await settle(60);
    await userEvent.click(screen.getByRole("button", { name: /^Actions for /i }));
    await settle(40);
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
    await userEvent.click(screen.getByRole("button", { name: /^Actions for /i }));
    await settle(40);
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
    const aroundRequests: number[] = [];
    mockArchiveFetch(aroundRequests);
    const { host, unmount } = renderArchive(`/portal/archive/${ARCHIVE_SESSION.session_id}?incarnation=1`);
    await settle(200);

    await userEvent.click(screen.getByRole("button", { name: "Load later turns" }));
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
    unmount();
    host.remove();
  });

  it("P2-09: Back to the same deep citation after clearing it scrolls the cited turn into view and focuses it", async () => {
    document.documentElement.dataset["theme"] = "light";
    const aroundRequests: number[] = [];
    mockArchiveFetch(aroundRequests);
    const { host, history, unmount } = renderArchive(`/portal/archive/${ARCHIVE_SESSION.session_id}?incarnation=1#turn-40`);
    await settle(200);
    const reader = host.querySelector<HTMLElement>("section[aria-label='Memory and transcript reader'] .overflow-y-auto");
    const turn40 = (): HTMLElement | null => host.querySelector<HTMLElement>("#turn-40");
    expect(reader).not.toBeNull();
    expect(document.activeElement).toBe(turn40());
    if (reader === null) return;

    // Select the same session from the sidebar (no hash) and read from its first turn.
    await userEvent.click(screen.getByRole("button", { name: /Paged Session/ }));
    await settle(200);
    expect(turn40()).toBeNull();
    expect(host.querySelector("#turn-1")).not.toBeNull();
    reader.scrollTop = 0;
    reader.dispatchEvent(new Event("scroll"));
    await settle(80);

    history.back();
    await settle(240);
    expect(aroundRequests).toEqual([40, 40]);
    const cited = turn40();
    expect(cited).not.toBeNull();
    const readerBox = reader.getBoundingClientRect();
    const citedBox = cited?.getBoundingClientRect();
    expect(citedBox !== undefined && citedBox.bottom > readerBox.top && citedBox.top < readerBox.bottom).toBe(true);
    expect(document.activeElement).toBe(cited);
    unmount();
    host.remove();
  });

  it("P2-07: a later page that returns an already visible task at a newer version updates that card in place", async () => {
    document.documentElement.dataset["theme"] = "light";
    vi.spyOn(globalThis, "fetch").mockImplementation((input) => {
      const url = urlOf(input);
      if (url.startsWith("/portal/api/board")) {
        // Y moved by another member re-sorts by `updated_at` and reappears at v3 on page 2.
        if (url.includes("cursor=page-2")) return Promise.resolve(boardPage([makeTask(2, { state: "done", lock_version: 3 }), makeTask(3)], null));
        return Promise.resolve(boardPage([makeTask(1), makeTask(2)], "page-2"));
      }
      return Promise.resolve(jsonResponse({}));
    });

    renderBoard();
    await settle(160);
    expect(stateSelect("SYM-2")?.dataset["value"]).toBe("open");
    await userEvent.click(screen.getByRole("button", { name: "Load more tasks" }));
    await settle(120);
    expect(stateSelect("SYM-2")?.dataset["value"]).toBe("done");
    expect(screen.queryAllByRole("combobox", { name: /State for SYM-2$/ })).toHaveLength(1);
    expect(stateSelect("SYM-3")).not.toBeNull();
  });

  it("P2-08: an inline Approve stays settled when the follow-on notes readback fails", async () => {
    document.documentElement.dataset["theme"] = "light";
    let noteReads = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const url = urlOf(input);
      if (url.startsWith("/portal/api/archive/memory-notes")) {
        noteReads += 1;
        if (noteReads > 1) return Promise.resolve(jsonResponse({ error: "unavailable" }, 500));
        return Promise.resolve(jsonResponse({ notes: [makeNote([makeRevision("proposed")])], has_more: false, next_cursor: null }));
      }
      if (url.includes("/approve") && init?.method === "POST") return Promise.resolve(jsonResponse({ ok: true }));
      if (url.startsWith("/portal/api/archive/sessions?")) {
        return Promise.resolve(jsonResponse({ mode: "browse", query: "", sessions: [], turn_hits: [], has_more: false, next_cursor: null }));
      }
      return Promise.resolve(jsonResponse({}));
    });
    const { host, unmount } = renderArchive(`/portal/archive/${ARCHIVE_SESSION.session_id}?view=memory`);
    await settle(200);
    expect(screen.queryByRole("button", { name: "Reject" })).not.toBeNull();

    await userEvent.click(screen.getByRole("button", { name: "Approve" }));
    await settle(160);
    expect(noteReads).toBe(2);
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
    await settle(120);
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
    unmount();
    host.remove();
  });

  it("reuses the original clientMsgId and payload when retrying a timed-out tool approval", async () => {
    document.documentElement.dataset["theme"] = "light";
    const channel = new WorkroomChannel({
      join: () => undefined,
      pullSnapshot: () => undefined,
    });
    channel.connect();
    channel.applyJoinReply({
      mode: "snapshot",
      room_seq: 1,
      state_version: 1,
      redaction_version: 0,
      recent_events: [],
      finalized_turns: [],
      active_turns: [],
      contract_revision: null,
      driver: {
        driver_user_id: FIXTURE_USER.id,
        driver_revision: 1,
        execution_mode: "interactive",
        mode_generation: 1,
      },
      plan: [],
      worktree_claim: null,
      gdd_stage: null,
      active_runs: [],
      pending_approvals: [
        {
          approval_id: "0193ad10-0000-7000-8000-00000000a101",
          run_id: "0193ad10-0000-7000-8000-00000000b101",
          turn_id: "turn-01",
          status: "pending",
          payload: { tool: "shell", command: "rm -rf /tmp/x" },
        },
      ],
      diff: null,
      artifacts: [],
      latest_switch: null,
    });

    const sent: { kind: string; payload: Readonly<Record<string, unknown>>; id: string }[] = [];
    let seq = 0;
    const holder: { view: WorkroomView | null } = { view: null };
    render(() => {
      const view = createWorkroomView(channel);
      holder.view = view;
      const source: WorkroomSource = {
        workroomId: "0193ad10-0000-7000-8000-00000000c101",
        channel,
        view,
        state: () => "live",
        send: (kind, payload, clientMsgId) => {
          const id = clientMsgId ?? `cmd-${String(++seq)}`;
          sent.push({ kind, payload, id });
          channel.beginCommand(kind, id, payload);
          view.sync();
          return id;
        },
        history: () => Promise.resolve(null),
      };
      return <Inspector source={source} userId={FIXTURE_USER.id} tab="participants" onTab={() => undefined} />;
    });
    holder.view?.sync();
    await settle(60);

    await userEvent.click(screen.getByRole("button", { name: "Reject Tool" }));
    await settle(60);
    expect(sent).toHaveLength(1);
    expect(sent[0]).toEqual({
      kind: "approve_tool",
      payload: { approval_request_id: "0193ad10-0000-7000-8000-00000000a101", decision: "rejected" },
      id: "cmd-1",
    });

    // Simulate command push timeout -> status becomes unknown.
    channel.commandTimedOut("cmd-1");
    holder.view?.sync();
    await settle(60);

    // Replacement Approve/Reject buttons are hidden; only same-ID retry for the original rejection is shown.
    expect(screen.queryByRole("button", { name: "Approve Tool" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Reject Tool" })).toBeNull();
    const retryBtn = screen.getByRole("button", { name: "Retry Reject Tool" });
    await userEvent.click(retryBtn);
    await settle(60);

    expect(sent).toHaveLength(2);
    expect(sent[1]).toEqual(sent[0]);
  });
});
