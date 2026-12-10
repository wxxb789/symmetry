import type { JSX } from "@solidjs/web";
import { useLocation, useNavigate, useParams, useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, onSettled } from "solid-js";
import {
  approveMemoryRevision,
  editMemoryNote,
  fetchMemoryNoteRevisions,
  fetchMemoryNotes,
  fetchSessions,
  fetchSessionTurns,
  formatApiError,
  quarantineTurns,
  rejectMemoryRevision,
  supersedeMemoryNote,
  toggleMemoryPin,
} from "../lib/portal-api.ts";
import type {
  ArchivedSession,
  ArchivedTurn,
  MemberSummary,
  MemoryNote,
  MemoryRevision,
  ProjectSummary,
  SearchTurnHit,
} from "../lib/portal-schemas.ts";
import type { EditNotePayload, LoadedRevisionsPage } from "./dreaming-memory.tsx";
import { parseTurnHash, SessionsMemoryView } from "./sessions-view.tsx";

export { SessionsMemoryView, type SessionsMemoryViewProps } from "./sessions-view.tsx";

export default function SessionsPage(): JSX.Element {
  const params = useParams();
  const location = useLocation();
  const navigate = useNavigate();
  const [search] = useSearchParams();

  const [sessions, setSessions] = createSignal<readonly ArchivedSession[]>([]);
  const [turnHits, setTurnHits] = createSignal<readonly SearchTurnHit[]>([]);
  const [projects, setProjects] = createSignal<readonly ProjectSummary[]>([]);
  const [members, setMembers] = createSignal<readonly MemberSummary[]>([]);
  const [nextSessionsCursor, setNextSessionsCursor] = createSignal<string | null>(null);
  const [nextTurnHitsCursor, setNextTurnHitsCursor] = createSignal<string | null>(null);

  const [turns, setTurns] = createSignal<readonly ArchivedTurn[]>([]);
  const [hasOlderTurns, setHasOlderTurns] = createSignal(false);
  const [hasNewerTurns, setHasNewerTurns] = createSignal(false);
  const [selectedSession, setSelectedSession] = createSignal<ArchivedSession | null>(null);

  const [notes, setNotes] = createSignal<readonly MemoryNote[]>([]);
  const [nextNotesCursor, setNextNotesCursor] = createSignal<string | null>(null);

  const [loadingSessions, setLoadingSessions] = createSignal(true);
  const [loadingTurns, setLoadingTurns] = createSignal(false);
  const [loadingNotes, setLoadingNotes] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const [statusMessage, setStatusMessage] = createSignal<string | null>(null);
  const [mutationError, setMutationError] = createSignal<string | null>(null);
  const [cacheEpoch, setCacheEpoch] = createSignal(0);
  const [redactedRevisionIds, setRedactedRevisionIds] = createSignal<ReadonlySet<string>>(new Set());

  // P2-08: Separate AbortControllers for session list vs turn-hit paging so paging one
  // result set NEVER aborts or overwrites the other result set or its cursor!
  let sessionsListController: AbortController | null = null;
  let turnHitsController: AbortController | null = null;
  let turnsController: AbortController | null = null;
  let notesController: AbortController | null = null;
  const revisionControllers = new Map<string, AbortController>();
  // Monotonic read generation: incrementing on quarantine immediately invalidates any in-flight stale response!
  let archiveReadEpoch = 0;
  // P2-01: Monotonic transcript request generation so superseded/stale reads NEVER clobber or stick `loadingTurns`.
  let turnsRequestGen = 0;
  let activeTurnsTupleKey = "";
  let activeSearchFilterKey = "";

  // P2-01: Single source of truth for selection coordinates = URL (`/portal/archive/:sessionId?incarnation=...#turn-...`
  // or `/portal/sessions?session=...&incarnation=...&turn=...`). Browser Back/Forward automatically triggers reload!
  const urlSessionId = createMemo((): string | null => {
    const pathId = params["sessionId"];
    if (typeof pathId === "string" && pathId !== "") return pathId;
    const queryId = search["session"];
    return typeof queryId === "string" && queryId !== "" ? queryId : null;
  });

  const urlIncarnation = createMemo((): number | undefined => {
    const raw = Number(search["incarnation"]);
    return Number.isInteger(raw) && raw > 0 ? raw : undefined;
  });

  const urlTurnSeq = createMemo((): number | null => {
    const hashTurn = parseTurnHash(location.hash);
    if (hashTurn !== null) return hashTurn;
    const raw = Number(search["turn"]);
    return Number.isInteger(raw) && raw > 0 ? raw : null;
  });

  const currentFilters = () => {
    const q = typeof search["q"] === "string" ? search["q"] : undefined;
    const projectId = typeof search["project"] === "string" ? search["project"] : undefined;
    const author = typeof search["author"] === "string" ? search["author"] : undefined;
    const harness = typeof search["harness"] === "string" ? search["harness"] : undefined;
    const outcome = typeof search["outcome"] === "string" ? search["outcome"] : undefined;
    const branch = typeof search["branch"] === "string" ? search["branch"] : undefined;
    return {
      ...(q === undefined ? {} : { query: q }),
      ...(projectId === undefined ? {} : { project_id: projectId }),
      ...(author === undefined ? {} : { author }),
      ...(harness === undefined ? {} : { harness }),
      ...(outcome === undefined ? {} : { outcome }),
      ...(branch === undefined ? {} : { branch }),
    };
  };

  const navigateToCoordinates = (sessionId: string, incarnation?: number, turnSeq?: number): void => {
    const nextSearch = new URLSearchParams();
    for (const key of ["q", "project", "author", "harness", "outcome", "branch", "lens"]) {
      const val = search[key];
      if (typeof val === "string" && val !== "") nextSearch.set(key, val);
    }
    if (incarnation !== undefined && incarnation > 0) nextSearch.set("incarnation", String(incarnation));
    const qs = nextSearch.toString();
    const hash = turnSeq !== undefined && turnSeq > 0 ? `#turn-${String(turnSeq)}` : "";
    navigate(`/portal/archive/${encodeURIComponent(sessionId)}${qs === "" ? "" : `?${qs}`}${hash}`);
  };

  const loadTurns = (sessionId: string, incarnation?: number, aroundTurn?: number | null): void => {
    turnsController?.abort();
    const controller = new AbortController();
    turnsController = controller;
    const epoch = archiveReadEpoch;
    const reqGen = ++turnsRequestGen;
    activeTurnsTupleKey = `${sessionId}:${String(incarnation ?? 0)}:${String(aroundTurn ?? 0)}`;
    setLoadingTurns(true);
    setHasOlderTurns(false);
    setHasNewerTurns(false);
    setError(null);
    void fetchSessionTurns(
      sessionId,
      {
        ...(incarnation === undefined ? {} : { incarnation }),
        ...(aroundTurn != null && aroundTurn > 0 ? { around_turn: aroundTurn } : {}),
      },
      controller.signal,
    ).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch || reqGen !== turnsRequestGen) return;
      setLoadingTurns(false);
      if (res.ok) {
        setSelectedSession(res.data.session);
        setTurns(res.data.turns);
        setHasOlderTurns(res.data.has_older === true);
        setHasNewerTurns(res.data.has_newer === true);
      } else {
        setError(formatApiError(res.error, "Failed to load transcript"));
      }
    });
  };

  // P2-08: Decoupled initial load vs independent session-page append vs independent turn-hits append.
  const loadArchiveSearch = (): void => {
    sessionsListController?.abort();
    turnHitsController?.abort();
    const controller = new AbortController();
    sessionsListController = controller;
    turnHitsController = null;
    const epoch = archiveReadEpoch;
    const filters = currentFilters();
    const filterKey = JSON.stringify(filters);
    activeSearchFilterKey = filterKey;
    setLoadingSessions(true);
    setError(null);
    void fetchSessions(filters, controller.signal).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch || filterKey !== activeSearchFilterKey) return;
      setLoadingSessions(false);
      if (res.ok) {
        if (res.data.projects !== undefined) setProjects(res.data.projects);
        if (res.data.members !== undefined) setMembers(res.data.members);
        setSessions(res.data.sessions);
        setTurnHits(res.data.turn_hits);
        setNextSessionsCursor(res.data.has_more ? (res.data.next_cursor ?? null) : null);
        setNextTurnHitsCursor(res.data.turns_has_more === true ? (res.data.turns_next_cursor ?? null) : null);

        // If URL has no explicit session selected, default to loading the first visible session.
        if (urlSessionId() === null) {
          const first = res.data.sessions[0];
          if (first !== undefined) {
            loadTurns(first.session_id, first.incarnation_seq ?? 1, null);
          }
        }
      } else {
        setError(formatApiError(res.error, "Archive query failed"));
      }
    });
  };

  const loadMoreSessionsPage = (): void => {
    const cursor = nextSessionsCursor();
    if (cursor === null) return;
    sessionsListController?.abort();
    const controller = new AbortController();
    sessionsListController = controller;
    const epoch = archiveReadEpoch;
    const filters = currentFilters();
    const filterKey = JSON.stringify(filters);
    void fetchSessions({ ...filters, cursor }, controller.signal).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch || filterKey !== activeSearchFilterKey) return;
      if (res.ok) {
        setSessions((prev) => [...prev, ...res.data.sessions]);
        setNextSessionsCursor(res.data.has_more ? (res.data.next_cursor ?? null) : null);
      } else {
        setError(formatApiError(res.error, "Failed to load more sessions"));
      }
    });
  };

  const loadMoreTurnHitsPage = (): void => {
    const turnsCursor = nextTurnHitsCursor();
    if (turnsCursor === null) return;
    turnHitsController?.abort();
    const controller = new AbortController();
    turnHitsController = controller;
    const epoch = archiveReadEpoch;
    const filters = currentFilters();
    const filterKey = JSON.stringify(filters);
    void fetchSessions({ ...filters, turns_cursor: turnsCursor }, controller.signal).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch || filterKey !== activeSearchFilterKey) return;
      if (res.ok) {
        setTurnHits((prev) => [...prev, ...res.data.turn_hits]);
        setNextTurnHitsCursor(res.data.turns_has_more === true ? (res.data.turns_next_cursor ?? null) : null);
      } else {
        setError(formatApiError(res.error, "Failed to load more turn matches"));
      }
    });
  };

  const loadNotes = (append = false): void => {
    notesController?.abort();
    const controller = new AbortController();
    notesController = controller;
    const epoch = archiveReadEpoch;
    if (!append) setLoadingNotes(true);
    const cursor = append ? nextNotesCursor() : null;
    void fetchMemoryNotes(cursor === null ? {} : { cursor }, controller.signal).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch) return;
      setLoadingNotes(false);
      if (res.ok) {
        setNotes((prev) => (append ? [...prev, ...res.data.notes] : res.data.notes));
        setNextNotesCursor(res.data.has_more === true ? (res.data.next_cursor ?? null) : null);
      } else {
        setError(formatApiError(res.error, "Failed to load memory notes"));
      }
    });
  };

  // P2-08: Debounce search query typing so rapid typing does not flood PG FTS queries.
  let searchDebounceTimer: number | undefined;
  createEffect(
    () => [search["q"], search["project"], search["author"], search["harness"], search["outcome"], search["branch"]] as const,
    ([q]) => {
      window.clearTimeout(searchDebounceTimer);
      const delay = typeof q === "string" && q.trim() !== "" ? 220 : 0;
      if (delay === 0) {
        loadArchiveSearch();
      } else {
        searchDebounceTimer = window.setTimeout(() => loadArchiveSearch(), delay);
      }
      return () => {
        window.clearTimeout(searchDebounceTimer);
        sessionsListController?.abort();
        turnHitsController?.abort();
      };
    },
  );

  // P2-01: Track URL coordinate changes (including browser Back/Forward) as single selection state!
  // Also handle transition back to "no session selected" cleanly (abort in-flight read and clear stale transcript).
  createEffect(
    () => [urlSessionId(), urlIncarnation(), urlTurnSeq()] as const,
    ([sid, inc, turn]) => {
      if (sid !== null) {
        loadTurns(sid, inc, turn);
      } else {
        turnsRequestGen += 1;
        activeTurnsTupleKey = "";
        turnsController?.abort();
        setLoadingTurns(false);
        setSelectedSession(null);
        setTurns([]);
        setHasOlderTurns(false);
        setHasNewerTurns(false);
      }
    },
  );

  onSettled(() => {
    loadNotes(false);
    return () => {
      window.clearTimeout(searchDebounceTimer);
      sessionsListController?.abort();
      turnHitsController?.abort();
      turnsController?.abort();
      notesController?.abort();
      for (const ctrl of revisionControllers.values()) ctrl.abort();
      revisionControllers.clear();
    };
  });

  const loadTurnWindow = (direction: "older" | "newer"): void => {
    if (loadingTurns()) return;
    const sess = selectedSession();
    const list = turns();
    if (sess === null || list.length === 0) return;
    const urlSid = urlSessionId();
    if (urlSid !== null && urlSid !== sess.session_id) return;
    const boundary = direction === "older" ? list[0]?.turn_seq : list.at(-1)?.turn_seq;
    if (boundary === undefined) return;
    const expectedTuple = activeTurnsTupleKey;
    turnsController?.abort();
    const controller = new AbortController();
    turnsController = controller;
    const epoch = archiveReadEpoch;
    const reqGen = ++turnsRequestGen;
    void fetchSessionTurns(
      sess.session_id,
      {
        incarnation: sess.incarnation_seq ?? 1,
        ...(direction === "older" ? { before_turn: boundary } : { after_turn: boundary }),
      },
      controller.signal,
    ).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch || reqGen !== turnsRequestGen || expectedTuple !== activeTurnsTupleKey) return;
      if (res.ok) {
        if (direction === "older") {
          setTurns((prev) => [...res.data.turns, ...prev]);
          setHasOlderTurns(res.data.has_older === true);
        } else {
          setTurns((prev) => [...prev, ...res.data.turns]);
          setHasNewerTurns(res.data.has_newer === true);
        }
      } else {
        setError(formatApiError(res.error, "Failed to load more turns"));
      }
    });
  };

  // P1-04: Canonical `turn_ids: [...]` payload + consume Control's exact `redacted_revisions` receipt,
  // abort & fence all in-flight archive/memory/history reads, synchronously evict EVERY affected
  // revision (including non-citation input dependencies & cached histories), and refetch fresh!
  const handleQuarantine = (turn: ArchivedTurn): void => {
    setStatusMessage(null);
    setMutationError(null);
    const projectId = selectedSession()?.project_id;
    void quarantineTurns({
      turn_ids: [turn.turn_id],
      ...(projectId === undefined ? {} : { project_id: projectId }),
      reason: "Operator quarantine from Session Explorer",
    }).then((res) => {
      if (res.ok) {
        const redactedRevs = new Set(res.data.redacted_revisions ?? []);
        const quarantinedIds = new Set(res.data.turn_ids ?? [turn.turn_id]);
        quarantinedIds.add(turn.turn_id);

        // Supersede & abort every concurrent stale archive/memory/revision-history request!
        archiveReadEpoch += 1;
        turnsRequestGen += 1;
        sessionsListController?.abort();
        turnHitsController?.abort();
        turnsController?.abort();
        notesController?.abort();
        for (const ctrl of revisionControllers.values()) ctrl.abort();
        revisionControllers.clear();
        setLoadingTurns(false);

        if (redactedRevs.size > 0) {
          setRedactedRevisionIds((prev) => new Set([...prev, ...redactedRevs]));
        }
        setCacheEpoch((e) => e + 1);

        // Synchronously evict quarantined turn content, matching search hits, AND EVERY note/proposal/revision
        // referenced in Control's authoritative `redacted_revisions` (including non-citation input dependencies)!
        setTurns((prev) =>
          prev.map((t) =>
            quarantinedIds.has(t.turn_id)
              ? { ...t, is_quarantined: true, content_text: "", tool_name: null, files_touched: [] }
              : t,
          ),
        );
        setTurnHits((prev) => prev.filter((h) => !quarantinedIds.has(h.turn_id)));
        setNotes((prev) => {
          const next: MemoryNote[] = [];
          for (const n of prev) {
            const currentRedacted =
              n.current_revision !== null &&
              (redactedRevs.has(n.current_revision.revision_id) ||
                n.current_revision.citations.some((c) => quarantinedIds.has(c.turn_id)));
            if (currentRedacted) continue;
            const filteredProposals = n.pending_proposals.filter(
              (p) => !redactedRevs.has(p.revision_id) && !p.citations.some((c) => quarantinedIds.has(c.turn_id)),
            );
            const filteredRevisions = n.revisions.filter(
              (r) => !redactedRevs.has(r.revision_id) && !r.citations.some((c) => quarantinedIds.has(c.turn_id)),
            );
            next.push({
              ...n,
              pending_proposals: filteredProposals,
              revisions: filteredRevisions,
            });
          }
          return next;
        });
        setStatusMessage(`Quarantined turn #${String(turn.turn_seq)} and purged derived views.`);

        // Refetch fresh authoritative projections bound to current URL tuple (never stale selectedSession!).
        loadArchiveSearch();
        loadNotes(false);
        const currentUrlSid = urlSessionId();
        if (currentUrlSid !== null) {
          loadTurns(currentUrlSid, urlIncarnation(), urlTurnSeq());
        } else {
          const sess = selectedSession();
          if (sess !== null) loadTurns(sess.session_id, sess.incarnation_seq ?? 1, null);
        }
      } else {
        const label = res.error.kind === "network" ? "Quarantine outcome unknown (transport error — refresh to verify)" : "Quarantine rejected";
        setMutationError(formatApiError(res.error, label));
      }
    });
  };

  const handlePin = async (note: MemoryNote, pinned: boolean): Promise<boolean> => {
    setMutationError(null);
    const res = await toggleMemoryPin(note.note_id, pinned, note.lock_version);
    if (res.ok) {
      const nextVersion = typeof res.data["lock_version"] === "number" ? res.data["lock_version"] : (note.lock_version ?? 1) + 1;
      setNotes((prev) => prev.map((n) => (n.note_id === note.note_id ? { ...n, pinned, lock_version: nextVersion } : n)));
      setStatusMessage(pinned ? "Memory note pinned." : "Memory note unpinned.");
      return true;
    }
    setMutationError(formatApiError(res.error, "Pin update failed"));
    return false;
  };

  const handleApprove = async (note: MemoryNote, revision: MemoryRevision): Promise<boolean> => {
    setMutationError(null);
    const res = await approveMemoryRevision(revision.revision_id, {
      ...(note.lock_version === undefined ? {} : { expected_lock_version: note.lock_version }),
      expected_disposition: revision.disposition,
    });
    if (res.ok) {
      setStatusMessage("Approved proposal revision.");
      loadNotes(false);
      return true;
    }
    setMutationError(formatApiError(res.error, "Approve proposal failed"));
    return false;
  };

  const handleReject = async (note: MemoryNote, revision: MemoryRevision): Promise<boolean> => {
    setMutationError(null);
    const res = await rejectMemoryRevision(revision.revision_id, {
      ...(note.lock_version === undefined ? {} : { expected_lock_version: note.lock_version }),
      expected_disposition: revision.disposition,
    });
    if (res.ok) {
      setStatusMessage("Rejected proposal revision.");
      loadNotes(false);
      return true;
    }
    setMutationError(formatApiError(res.error, "Reject proposal failed"));
    return false;
  };

  const handleEdit = async (noteId: string, payload: EditNotePayload): Promise<boolean> => {
    setMutationError(null);
    const res = await editMemoryNote(noteId, payload);
    if (res.ok) {
      setStatusMessage("Saved new human-verified memory revision.");
      loadNotes(false);
      return true;
    }
    setMutationError(formatApiError(res.error, "Save revision failed"));
    return false;
  };

  const handleSupersede = async (note: MemoryNote, byNoteId: string): Promise<boolean> => {
    setMutationError(null);
    const res = await supersedeMemoryNote(note.note_id, byNoteId, note.lock_version);
    if (res.ok) {
      setStatusMessage("Marked note as superseded.");
      loadNotes(false);
      return true;
    }
    setMutationError(formatApiError(res.error, "Supersede failed"));
    return false;
  };

  const handleLoadRevisions = async (noteId: string, cursor?: string | null): Promise<LoadedRevisionsPage | null> => {
    revisionControllers.get(noteId)?.abort();
    const controller = new AbortController();
    revisionControllers.set(noteId, controller);
    const epoch = archiveReadEpoch;
    const res = await fetchMemoryNoteRevisions(
      noteId,
      cursor == null ? {} : { cursor },
      controller.signal,
    );
    if (controller.signal.aborted || epoch !== archiveReadEpoch) return null;
    revisionControllers.delete(noteId);
    if (res.ok) {
      return {
        revisions: res.data.revisions,
        hasMore: res.data.has_more === true,
        nextCursor: res.data.next_cursor ?? null,
      };
    }
    setMutationError(formatApiError(res.error, "Failed to load revision history"));
    return null;
  };

  return (
    <SessionsMemoryView
      sessions={sessions()}
      turnHits={turnHits()}
      turns={turns()}
      selectedSession={selectedSession()}
      notes={notes()}
      projects={projects()}
      members={members()}
      hasMoreSessions={nextSessionsCursor() !== null}
      hasMoreTurnHits={nextTurnHitsCursor() !== null}
      hasOlderTurns={hasOlderTurns()}
      hasNewerTurns={hasNewerTurns()}
      hasMoreNotes={nextNotesCursor() !== null}
      loadingSessions={loadingSessions()}
      loadingTurns={loadingTurns()}
      loadingNotes={loadingNotes()}
      error={error()}
      statusMessage={statusMessage()}
      mutationError={mutationError()}
      highlightTurnSeq={urlTurnSeq()}
      cacheInvalidationEpoch={cacheEpoch()}
      redactedRevisionIds={redactedRevisionIds()}
      onSelectSession={(sid, inc, turn) => navigateToCoordinates(sid, inc, turn)}
      onLoadMoreSessions={loadMoreSessionsPage}
      onLoadMoreTurnHits={loadMoreTurnHitsPage}
      onLoadOlderTurns={() => loadTurnWindow("older")}
      onLoadNewerTurns={() => loadTurnWindow("newer")}
      onLoadMoreNotes={() => loadNotes(true)}
      onQuarantineTurn={handleQuarantine}
      onPinNote={handlePin}
      onApproveRevision={handleApprove}
      onRejectRevision={handleReject}
      onEditNote={handleEdit}
      onSupersedeNote={handleSupersede}
      onLoadRevisions={handleLoadRevisions}
    />
  );
}
