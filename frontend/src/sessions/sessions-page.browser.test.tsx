import { useNavigate, type Navigator, type RouteDefinition } from "@solidjs/router";
import { describe, expect, it } from "vitest";
import { page } from "vitest/browser";
import { json, stubFetch, type FetchStub, type HttpCall, type Route } from "../test-support/http.ts";
import {
  archiveSession,
  archiveTurn,
  memoryNote,
  memoryNotes,
  memoryRevision,
  PROJECT,
  sessions,
  sessionTurns,
  type ArchiveSession,
  type ArchiveTurn,
  type MemoryNote,
} from "../test-support/portal.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { contract, USER_ID, uuid } from "../test-support/wire.ts";
import SessionsPage from "./sessions-page.tsx";

const A: ArchiveSession = archiveSession({ session_id: uuid(201), title: "Session Alpha", incarnation_seq: 2, turn_count: 70 });
const B: ArchiveSession = archiveSession({ session_id: uuid(202), title: "Session Beta" });
const turnsOf = (session: ArchiveSession, from: number, to: number): ArchiveTurn[] =>
  Array.from({ length: to - from + 1 }, (_, i) =>
    archiveTurn(from + i, { session_id: session.session_id, incarnation_seq: session.incarnation_seq, content_text: `${session.title} says ${String(from + i)}.` }),
  );
const view = (session: ArchiveSession, turns: ArchiveTurn[], more: { has_newer?: boolean } = {}) => sessionTurns(turns, { session, ...more });

const SESSIONS = "GET /portal/api/archive/sessions";
const NOTES = "GET /portal/api/archive/memory-notes";
const QUARANTINE = "POST /api/v2/archive/quarantine";
const turnsRoute = (session: ArchiveSession): string => `GET /portal/api/archive/sessions/${session.session_id}/turns`;
const url = (call: HttpCall): URL => new URL(call.url, location.origin);

function archive(routes: Record<string, Route> = {}): FetchStub {
  return stubFetch({
    [SESSIONS]: sessions({ sessions: [A, B] }),
    [NOTES]: memoryNotes(),
    [turnsRoute(A)]: view(A, turnsOf(A, 1, 2)),
    [turnsRoute(B)]: view(B, turnsOf(B, 1, 2)),
    ...routes,
  });
}

/** Both archive routes mount `SessionsPage`, each as its own root, like the portal router. */
function openAt(path: string): { navigate: Navigator } {
  const handle = {} as { navigate: Navigator };
  const Page = () => {
    handle.navigate = useNavigate();
    return (
      <div style={{ height: "600px", display: "flex" }}>
        <SessionsPage />
      </div>
    );
  };
  const routes: RouteDefinition[] = [
    { path: "/sessions", component: Page },
    { path: "/archive/:sessionId", component: Page },
  ];
  renderAtRoute(path, () => null, { routes });
  return handle;
}

const receipt = (turnIds: string[], redactedRevisions: string[] = []) =>
  contract("archive-quarantine-receipt", {
    affected_sessions: [A.session_id],
    flagged_credential_ids: [],
    quarantined_turns: turnIds.length,
    redacted_revisions: redactedRevisions,
    revoked_lease_count: 0,
    rotation_flagged: false,
    turn_ids: turnIds,
  });

const article = (seq: number): HTMLElement | null => document.getElementById(`turn-${String(seq)}`);
const quarantine = async (seq: number): Promise<void> => {
  await expect.poll(() => article(seq)).not.toBeNull();
  await page.elementLocator(article(seq) as HTMLElement).getByRole("button", { name: "Quarantine" }).click();
};
const shows = (text: string) => expect.poll(() => document.body.textContent).toContain(text);
const text = (): string => document.body.textContent;
const unavailable = (): Response => json({ error: "unavailable" }, 503);

const TURN_1 = uuid(1001);
const citation = { turn_id: TURN_1, session_id: A.session_id, incarnation_seq: 2, turn_seq: 1, excerpt: "secret" };
const note = (n: number, title: string, overrides: Partial<MemoryNote> = {}, revision: Parameters<typeof memoryRevision>[0] = {}): MemoryNote =>
  memoryNote({ note_id: uuid(600 + n), current_revision: memoryRevision({ revision_id: uuid(700 + n), title, ...revision }), ...overrides });

const revision = (n: number, title: string, overrides: Parameters<typeof memoryRevision>[0] = {}) =>
  memoryRevision({ revision_id: uuid(800 + n), revision: n, title, disposition: "proposed", ...overrides });
const kept = note(3, "Unrelated note", {
  revision_count: 3,
  revisions: [],
  pending_proposals: [revision(1, "Citing proposal", { citations: [citation] }), revision(2, "Clean proposal")],
});

describe("quarantine", () => {
  it("sends the turn ids with project and reason, and removes the turn's content before the readback answers", async () => {
    const reload = Promise.withResolvers<Response>();
    let reads = 0;
    const http = archive({
      [turnsRoute(A)]: () => ((reads += 1) === 1 ? json(view(A, turnsOf(A, 1, 2))) : reload.promise),
      [QUARANTINE]: receipt([TURN_1]),
    });
    openAt("/portal/sessions");
    await quarantine(1);
    await expect.poll(() => reads).toBeGreaterThan(1);
    expect(text()).not.toContain("Session Alpha says 1.");
    expect(http.calls.find((call) => call.method === "POST")?.body).toEqual({
      schema_version: "symmetry.v2.archive_quarantine_request",
      turn_ids: [TURN_1],
      project_id: PROJECT.id,
      reason: "Operator quarantine from Session Explorer",
    });
  });

  it("evicts redacted and citing notes, proposals, loaded revisions and turn hits before any readback succeeds", async () => {
    const hit = {
      turn_id: TURN_1,
      session_id: A.session_id,
      incarnation_seq: 2,
      turn_seq: 1,
      role: "assistant",
      harness_kind: "codex",
      project_id: PROJECT.id,
      user_id: USER_ID,
      tool_name: null,
      files_touched: [],
      occurred_at: null,
      snippet: { text: "leaked hit", match_spans: [] as [number, number][] },
      match_field: "content_text" as const,
      matched_in: "content_text" as const,
      portal_path: "/portal/archive/x",
    };
    let down = false;
    const pending = Promise.withResolvers<Response>();
    const gate =
      (body: unknown): Route =>
      () =>
        down ? unavailable() : json(body);
    const http = archive({
      [SESSIONS]: gate(sessions({ sessions: [A], turn_hits: [hit] })),
      [turnsRoute(A)]: gate(view(A, turnsOf(A, 1, 2))),
      [NOTES]: gate(memoryNotes([note(1, "Citing note", {}, { citations: [citation] }), note(2, "Uncited derived note"), kept])),
      [`${NOTES}/${kept.note_id}/revisions`]: gate({
        note_id: kept.note_id,
        revisions: [revision(3, "Redacted history entry"), revision(4, "Clean history entry")],
        has_more: false,
        next_cursor: null,
      }),
      [QUARANTINE]: () => pending.promise,
    });
    const { navigate } = openAt("/portal/sessions");
    await quarantine(1);
    navigate("/portal/sessions?view=memory");
    await page.getByRole("button", { name: "Actions for Unrelated note" }).click();
    await page.getByRole("button", { name: "History (3)" }).click();
    await shows("Redacted history entry");
    expect(text()).toContain("leaked hit");
    const before = http.calls.length;
    down = true;
    pending.resolve(json(receipt([TURN_1], [uuid(702), uuid(803)])));
    await expect.poll(() => http.calls.length).toBeGreaterThan(before + 3);

    await shows("Unrelated note");
    for (const gone of ["Citing note", "Uncited derived note", "Citing proposal", "Redacted history entry", "leaked hit"]) {
      expect(text()).not.toContain(gone);
    }
    expect(text()).toContain("Clean proposal");
    const refetched = http.calls.slice(before).map((call) => url(call).pathname);
    expect(refetched).toEqual(expect.arrayContaining(["/portal/api/archive/sessions", "/portal/api/archive/memory-notes"]));
  });

  it.each(["note", "history"] as const)("discards a %s read that started before the receipt", async (kind) => {
    const stale = Promise.withResolvers<Response>();
    const target = note(3, "Unrelated note", { revision_count: 3, revisions: [] });
    const leaked = note(1, "Leaked note");
    const staleBody =
      kind === "note"
        ? memoryNotes([leaked])
        : { note_id: target.note_id, revisions: [memoryRevision({ title: "Leaked revision" })], has_more: false, next_cursor: null };
    let reads = 0;
    const first: Route = () => ((reads += 1) === 1 ? stale.promise : unavailable());
    const pending = Promise.withResolvers<Response>();
    archive({
      [NOTES]: kind === "note" ? first : memoryNotes([target]),
      ...(kind === "history" ? { [`${NOTES}/${target.note_id}/revisions`]: first } : {}),
      [QUARANTINE]: () => pending.promise,
    });
    const { navigate } = openAt("/portal/sessions");
    await quarantine(1);
    navigate("/portal/sessions?view=memory");
    if (kind === "history") {
      await page.getByRole("button", { name: "Actions for Unrelated note" }).click();
      await page.getByRole("button", { name: "History (3)" }).click();
    }
    await expect.poll(() => reads).toBe(1);
    pending.resolve(json(receipt([TURN_1])));
    await expect.poll(() => reads).toBeGreaterThan(1);
    stale.resolve(json(staleBody));
    await new Promise((resolve) => requestAnimationFrame(resolve));
    expect(text()).not.toContain("Leaked");
  });

  it("reaches the page that replaced the one it was requested from", async () => {
    const pending = Promise.withResolvers<Response>();
    let down = false;
    const http = archive({
      [NOTES]: () => (down ? unavailable() : json(memoryNotes([note(1, "Citing note", {}, { citations: [citation] })]))),
      [QUARANTINE]: () => pending.promise,
    });
    const { navigate } = openAt(`/portal/archive/${A.session_id}`);
    await quarantine(1);
    navigate("/portal/sessions?view=memory");
    await shows("Citing note");
    const before = http.calls.length;
    down = true;
    pending.resolve(json(receipt([TURN_1])));
    await expect.poll(() => text()).not.toContain("Citing note");
    expect(http.calls.slice(before).map((call) => url(call).pathname)).toContain("/portal/api/archive/memory-notes");
  });
});

/** Turn `seq` is highlighted, focused and inside the 600px page. */
async function expectCited(seq: number): Promise<void> {
  await expect.poll(() => document.activeElement?.id).toBe(`turn-${String(seq)}`);
  expect(article(seq)?.dataset["highlighted"]).toBe("true");
  const rect = (article(seq) as HTMLElement).getBoundingClientRect();
  expect(rect.top).toBeGreaterThanOrEqual(0);
  expect(rect.bottom).toBeLessThanOrEqual(600);
}

describe("transcript selection", () => {
  it("follows the URL to the cited turn, highlighted, in view and focused, and Back restores it", async () => {
    const http = archive({ [turnsRoute(A)]: view(A, turnsOf(A, 1, 40)) });
    const { navigate } = openAt(`/portal/archive/${A.session_id}?incarnation=2#turn-30`);
    await expectCited(30);
    const request = url(http.calls.find((call) => call.url.includes("/turns")) as HttpCall);
    expect(Object.fromEntries(request.searchParams)).toEqual({ incarnation: "2", around_turn: "30" });

    await page.getByRole("button", { name: /Session Beta/ }).click();
    await shows("Session Beta says 1.");
    navigate(-1);
    await expectCited(30);
    expect(text()).not.toContain("Session Beta says");
  });

  it("drops the previous transcript and its quarantine controls when the next read fails", async () => {
    archive({ [turnsRoute(B)]: unavailable });
    const { navigate } = openAt(`/portal/archive/${A.session_id}`);
    await shows("Session Alpha says 1.");
    navigate(`/portal/archive/${B.session_id}`);
    await expect.element(page.getByRole("alert")).toMatchTextContent("Failed to load transcript");
    expect(text()).not.toContain("Session Alpha says");
    expect(page.getByRole("button", { name: "Quarantine" }).query()).toBeNull();
  });

  it.each([
    { selected: "by the URL", path: `/portal/archive/${A.session_id}` },
    { selected: "by default", path: "/portal/sessions" },
  ])("re-centres a refresh of the session selected $selected on the reader's turn and offset, past the first page", async ({ path }) => {
    const http = archive({
      [turnsRoute(A)]: (call) => {
        const query = url(call).searchParams;
        if (query.has("around_turn")) return json(view(A, turnsOf(A, 20, 70)));
        return json(query.has("after_turn") ? view(A, turnsOf(A, 31, 60)) : view(A, turnsOf(A, 1, 30), { has_newer: true }));
      },
      [QUARANTINE]: receipt([uuid(1046)]),
    });
    openAt(path);
    await page.getByRole("button", { name: "Load later turns" }).click();
    await expect.poll(() => article(45)).not.toBeNull();
    const reader = (article(45) as HTMLElement).closest(".overflow-y-auto") as HTMLElement;
    const offset = (): number => (article(45)?.getBoundingClientRect().top ?? Number.NaN) - reader.getBoundingClientRect().top;
    const scrolled = new Promise((resolve) => reader.addEventListener("scroll", resolve, { once: true }));
    reader.scrollTop += offset() - 20;
    await scrolled;
    await quarantine(45);

    await expect.poll(() => http.calls.some((call) => call.url.includes("around_turn=45"))).toBe(true);
    await expect.poll(() => article(70)).not.toBeNull();
    await expect.poll(() => Math.abs(offset() - 20)).toBeLessThan(2);
  });
});

const hits = (label: string) => ({
  turn_id: uuid(1001),
  session_id: A.session_id,
  incarnation_seq: 2,
  turn_seq: 1,
  role: "assistant",
  harness_kind: "codex",
  project_id: PROJECT.id,
  user_id: USER_ID,
  tool_name: null,
  files_touched: [],
  occurred_at: null,
  snippet: { text: label, match_spans: [] as [number, number][] },
  match_field: "content_text" as const,
  matched_in: "content_text" as const,
  portal_path: "/portal/archive/x",
});

describe("search", () => {

  it("opens the first session of the current read only, never of a superseded one", async () => {
    const slow = Promise.withResolvers<Response>();
    const http = archive({
      [SESSIONS]: (call) => (call.url.includes("harness=omp") ? json(sessions({ sessions: [B] })) : slow.promise),
    });
    const { navigate } = openAt("/portal/sessions");
    await expect.poll(() => http.calls.some((call) => call.url.includes("archive/sessions?"))).toBe(true);
    navigate("/portal/sessions?harness=omp");
    await shows("Session Beta says 1.");
    slow.resolve(json(sessions({ sessions: [A] })));
    await new Promise((resolve) => requestAnimationFrame(resolve));
    expect(http.calls.filter((call) => call.url.includes(`${A.session_id}/turns`))).toEqual([]);
  });

  it("pages sessions and turn hits independently, never sending a cursor under another filter", async () => {
    const slowSessions = Promise.withResolvers<Response>();
    const http = archive({
      [SESSIONS]: (call) => {
        const query = url(call).searchParams;
        if (query.get("harness") === "omp") return unavailable();
        if (query.has("cursor")) return slowSessions.promise;
        if (query.has("turns_cursor")) return json(sessions({ turn_hits: [hits("second hit")], turns_has_more: true, turns_next_cursor: "t2" }));
        return json(sessions({ sessions: [A], turn_hits: [hits("first hit")], has_more: true, next_cursor: "s1", turns_has_more: true, turns_next_cursor: "t1" }));
      },
    });
    const { navigate } = openAt("/portal/sessions");
    await page.getByRole("button", { name: "Load more sessions" }).click();
    await page.getByRole("button", { name: "Load more hits" }).click();
    await shows("second hit");
    slowSessions.resolve(json(sessions({ sessions: [B] })));
    await expect.element(page.getByRole("button", { name: /Session Beta/ })).toBeVisible();
    expect(text()).toContain("first hit");

    navigate("/portal/sessions?harness=omp");
    await expect.element(page.getByRole("alert")).toMatchTextContent("Archive query failed");
    expect(page.getByRole("button", { name: "Load more hits" }).query()).toBeNull();
    expect(page.getByRole("button", { name: "Load more sessions" }).query()).toBeNull();
    const cursors = http.calls.map(url).filter((u) => u.searchParams.has("cursor") || u.searchParams.has("turns_cursor"));
    expect(cursors.map((u) => u.search)).toEqual(["?cursor=s1&scope=sessions", "?turns_cursor=t1&scope=turns"]);
  });
});

it("keeps an inline-approved proposal settled when the notes readback fails", async () => {
  const proposal = memoryRevision({ revision_id: uuid(900), title: "Proposal", disposition: "proposed" });
  let reads = 0;
  archive({
    [NOTES]: () => ((reads += 1) === 1 ? json(memoryNotes([note(1, "Note", { pending_proposals: [proposal] })])) : unavailable()),
    [`POST /api/v2/archive/memory-revisions/${proposal.revision_id}/approve`]: {
      revision_id: proposal.revision_id,
      note_id: uuid(601),
      revision: 2,
      disposition: "approved",
      lock_version: 2,
    },
  });
  openAt("/portal/sessions?view=memory");
  await page.getByRole("button", { name: "Approve" }).click();
  await expect.poll(() => reads).toBeGreaterThan(1);
  await expect.element(page.getByRole("alert")).toMatchTextContent("Failed to load memory notes");
  expect(page.getByRole("button", { name: /^(Approve|Reject)$/ }).query()).toBeNull();
});
