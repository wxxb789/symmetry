import type { JSX } from "@solidjs/web";
import { useLocation, useNavigate, useParams, useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, onSettled, untrack } from "solid-js";
import { createLatest, type Latest } from "../lib/latest.ts";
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
} from "../lib/contract.ts";
import {
  currentArchiveReadEpoch,
  currentRedactedRevisionIds,
  notifyQuarantineCommitted,
  subscribeQuarantineCommitted,
} from "./archive-invalidation.ts";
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
  const [cacheEpoch, setCacheEpoch] = createSignal(currentArchiveReadEpoch());
  const [redactedRevisionIds, setRedactedRevisionIds] = createSignal<ReadonlySet<string>>(currentRedactedRevisionIds());

  // P2-08: One latest-wins slot per result set, so paging the session list NEVER aborts or overwrites
  // the turn-hit set or its cursor (and vice versa). Every read is also stale once a quarantine
  // advances the archive read epoch.
  const sessionListReads = createLatest(currentArchiveReadEpoch);
  const turnHitReads = createLatest(currentArchiveReadEpoch);
  const transcriptReads = createLatest(currentArchiveReadEpoch);
  const noteReads = createLatest(currentArchiveReadEpoch);
  /** One slot per note whose history was opened; bounded by the notes and dropped by `cancelReads`. */
  const revisionReads = new Map<string, Latest>();
  const cancelReads = (): void => {
    for (const reads of [sessionListReads, turnHitReads, transcriptReads, noteReads, ...revisionReads.values()]) reads.cancel();
    revisionReads.clear();
  };
  /** P2-09: Top visible turn the reader reported for the selected session; a refresh re-centers on it. */
  let visibleTurnSeq: number | null = null;
  let activeSearchFilterKey = "";
  // P2-08: Bind each paging cursor strictly to the `(filterKey, scope)` that produced it!
  let sessionsCursorFilterKey = "";
  let turnHitsCursorFilterKey = "";
  // Track component liveness so post-unmount quarantine callbacks still broadcast globally without touching disposed state.
  let disposed = false;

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
    // P2-01: Disown previous transcript immediately on tuple change so old content and its
    // Quarantine controls can NEVER remain visible while loading or after a failed read!
    const prevSess = selectedSession();
    if (prevSess !== null && (prevSess.session_id !== sessionId || (incarnation !== undefined && prevSess.incarnation_seq !== incarnation))) {
      setSelectedSession(null);
      setTurns([]);
      visibleTurnSeq = null;
    }
    setLoadingTurns(true);
    setHasOlderTurns(false);
    setHasNewerTurns(false);
    setError(null);
    void transcriptReads.run(
      "Failed to load transcript",
      (signal) =>
        fetchSessionTurns(
          sessionId,
          {
            ...(incarnation === undefined ? {} : { incarnation }),
            ...(aroundTurn != null && aroundTurn > 0 ? { around_turn: aroundTurn } : {}),
          },
          signal,
        ),
      (res) => {
        setLoadingTurns(false);
        if (res.ok) {
          setSelectedSession(res.data.session);
          setTurns(res.data.turns);
          setHasOlderTurns(res.data.has_older);
          setHasNewerTurns(res.data.has_newer);
        } else {
          // P2-01: Never expose a stale previous transcript or its Quarantine controls on failed exact read.
          setSelectedSession(null);
          setTurns([]);
          setHasOlderTurns(false);
          setHasNewerTurns(false);
          setError(res.message);
        }
      },
    );
  };

  /** If the URL has no explicit session selected, default to loading the first visible session. */
  const selectFirstSession = (first: ArchivedSession | undefined): void => {
    if (first === undefined || urlSessionId() !== null) return;
    // A refresh that keeps the same session selected stays on the reader's visible turn.
    const sameSession = selectedSession()?.session_id === first.session_id;
    loadTurns(first.session_id, first.incarnation_seq, sameSession ? visibleTurnSeq : null);
  };

  // P2-08: Decoupled initial load vs independent session-page append vs independent turn-hits append.
  const loadArchiveSearch = (): void => {
    turnHitReads.cancel();
    const filters = currentFilters();
    const filterKey = JSON.stringify(filters);
    activeSearchFilterKey = filterKey;
    // P2-08: Clear previous filter's cursors immediately so old hit/session paging buttons
    // cannot submit a previous cursor under new filters during an in-flight search!
    sessionsCursorFilterKey = "";
    turnHitsCursorFilterKey = "";
    setNextSessionsCursor(null);
    setNextTurnHitsCursor(null);
    setLoadingSessions(true);
    setError(null);
    void sessionListReads.run(
      "Archive query failed",
      (signal) => fetchSessions({ ...filters, scope: "both" }, signal),
      (res) => {
        setLoadingSessions(false);
        if (res.ok) {
          setProjects(res.data.projects);
          setMembers(res.data.members);
          setSessions(res.data.sessions);
          setTurnHits(res.data.turn_hits);
          sessionsCursorFilterKey = filterKey;
          turnHitsCursorFilterKey = filterKey;
          setNextSessionsCursor(res.data.has_more ? (res.data.next_cursor ?? null) : null);
          setNextTurnHitsCursor(res.data.turns_has_more ? (res.data.turns_next_cursor ?? null) : null);
          untrack(() => selectFirstSession(res.data.sessions[0]));
        } else {
          setError(res.message);
        }
      },
    );
  };

  const loadMoreSessionsPage = (): void => {
    const cursor = nextSessionsCursor();
    const filters = currentFilters();
    const filterKey = JSON.stringify(filters);
    if (cursor === null || loadingSessions() || filterKey !== activeSearchFilterKey || filterKey !== sessionsCursorFilterKey) return;
    void sessionListReads.run(
      "Failed to load more sessions",
      (signal) => fetchSessions({ ...filters, cursor, scope: "sessions" }, signal),
      (res) => {
        if (res.ok) {
          setSessions((prev) => [...prev, ...res.data.sessions]);
          sessionsCursorFilterKey = filterKey;
          setNextSessionsCursor(res.data.has_more ? (res.data.next_cursor ?? null) : null);
        } else {
          setError(res.message);
        }
      },
    );
  };

  const loadMoreTurnHitsPage = (): void => {
    const turnsCursor = nextTurnHitsCursor();
    const filters = currentFilters();
    const filterKey = JSON.stringify(filters);
    if (turnsCursor === null || loadingSessions() || filterKey !== activeSearchFilterKey || filterKey !== turnHitsCursorFilterKey) return;
    void turnHitReads.run(
      "Failed to load more turn matches",
      (signal) => fetchSessions({ ...filters, turns_cursor: turnsCursor, scope: "turns" }, signal),
      (res) => {
        if (res.ok) {
          setTurnHits((prev) => [...prev, ...res.data.turn_hits]);
          turnHitsCursorFilterKey = filterKey;
          setNextTurnHitsCursor(res.data.turns_has_more ? (res.data.turns_next_cursor ?? null) : null);
        } else {
          setError(res.message);
        }
      },
    );
  };

  const loadNotes = (append = false): void => {
    if (!append) setLoadingNotes(true);
    const cursor = append ? nextNotesCursor() : null;
    void noteReads.run(
      "Failed to load memory notes",
      (signal) => fetchMemoryNotes(cursor === null ? {} : { cursor }, signal),
      (res) => {
        setLoadingNotes(false);
        if (res.ok) {
          setNotes((prev) => (append ? [...prev, ...res.data.notes] : res.data.notes));
          setNextNotesCursor(res.data.has_more ? (res.data.next_cursor ?? null) : null);
        } else {
          setError(res.message);
        }
      },
    );
  };

  // P1-04: Apply a shared route-lifetime quarantine invalidation event to THIS mounted
  // SessionsPage root (even if quarantine was initiated from a prior disposed `/archive/:id` root!).
  const applyQuarantineInvalidation = (
    epoch: number,
    redactedRevs: ReadonlySet<string>,
    quarantinedIds: ReadonlySet<string>,
  ): void => {
    if (disposed) return;
    cancelReads();
    setLoadingTurns(false);

    setRedactedRevisionIds(new Set(redactedRevs));
    setCacheEpoch(epoch);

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

    loadArchiveSearch();
    loadNotes(false);
    // P2-09: A same-session refresh re-centers on the reader's visible turn (Control returns a bounded
    // `around_turn` window), so turns appended via "Load later turns" stay reachable.
    const sess = selectedSession();
    const currentUrlSid = urlSessionId();
    if (currentUrlSid !== null) {
      loadTurns(currentUrlSid, urlIncarnation(), (sess?.session_id === currentUrlSid ? visibleTurnSeq : null) ?? urlTurnSeq());
    } else if (sess !== null) {
      loadTurns(sess.session_id, sess.incarnation_seq, visibleTurnSeq);
    }
  };

  // P2-08: Debounce search query typing so rapid typing does not flood PG FTS queries.
  let searchDebounceTimer: number | undefined;
  createEffect(
    () => [search["q"], search["project"], search["author"], search["harness"], search["outcome"], search["branch"]] as const,
    ([q]) => {
      window.clearTimeout(searchDebounceTimer);
      const delay = typeof q === "string" && q.trim() !== "" ? 220 : 0;
      if (delay === 0) {
        untrack(loadArchiveSearch);
      } else {
        searchDebounceTimer = window.setTimeout(() => loadArchiveSearch(), delay);
      }
      return () => {
        window.clearTimeout(searchDebounceTimer);
        sessionListReads.cancel();
        turnHitReads.cancel();
      };
    },
  );

  // P2-01: Track URL coordinate changes (including browser Back/Forward) as single selection state!
  // Also handle transition back to "no session selected" cleanly (abort in-flight read and clear stale transcript).
  createEffect(
    () => [urlSessionId(), urlIncarnation(), urlTurnSeq()] as const,
    ([sid, inc, turn]) => {
      if (sid !== null) {
        untrack(() => loadTurns(sid, inc, turn));
      } else {
        transcriptReads.cancel();
        setLoadingTurns(false);
        setSelectedSession(null);
        setTurns([]);
        setHasOlderTurns(false);
        setHasNewerTurns(false);
      }
    },
  );

  onSettled(() => {
    const unsubscribe = subscribeQuarantineCommitted((ev) => {
      applyQuarantineInvalidation(ev.epoch, ev.redactedRevisions, ev.quarantinedTurnIds);
    });
    loadNotes(false);
    return () => {
      disposed = true;
      unsubscribe();
      window.clearTimeout(searchDebounceTimer);
      cancelReads();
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
    void transcriptReads.run(
      "Failed to load more turns",
      (signal) =>
        fetchSessionTurns(
          sess.session_id,
          {
            incarnation: sess.incarnation_seq,
            ...(direction === "older" ? { before_turn: boundary } : { after_turn: boundary }),
          },
          signal,
        ),
      (res) => {
        if (!res.ok) {
          setError(res.message);
        } else if (direction === "older") {
          setTurns((prev) => [...res.data.turns, ...prev]);
          setHasOlderTurns(res.data.has_older);
        } else {
          setTurns((prev) => [...prev, ...res.data.turns]);
          setHasNewerTurns(res.data.has_newer);
        }
      },
    );
  };

  // P1-04: Canonical `turn_ids: [...]` payload + consume Control's exact `redacted_revisions` receipt,
  // broadcast through the shared route-lifetime invalidation bus so BOTH the current AND any
  // newly mounted `/sessions` or `/archive/:sessionId` root synchronously evicts stale notes,
  // proposals, turns, and cached/in-flight revision histories and refetches fresh!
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
        const redactedRevs = res.data.redacted_revisions;
        const quarantinedIds = [...res.data.turn_ids, turn.turn_id];
        notifyQuarantineCommitted(redactedRevs, quarantinedIds);
        if (!disposed) {
          setStatusMessage(`Quarantined turn #${String(turn.turn_seq)} and purged derived views.`);
        }
      } else if (!disposed) {
        const label = res.error.kind === "network" ? "Quarantine outcome unknown (transport error — refresh to verify)" : "Quarantine rejected";
        setMutationError(formatApiError(res.error, label));
      }
    });
  };

  const handlePin = async (note: MemoryNote, pinned: boolean): Promise<boolean> => {
    setMutationError(null);
    const res = await toggleMemoryPin(note.note_id, pinned, note.lock_version);
    if (res.ok) {
      const nextVersion = res.data.lock_version;
      setNotes((prev) => prev.map((n) => (n.note_id === note.note_id ? { ...n, pinned, lock_version: nextVersion } : n)));
      setStatusMessage(pinned ? "Memory note pinned." : "Memory note unpinned.");
      return true;
    }
    setMutationError(formatApiError(res.error, "Pin update failed"));
    return false;
  };

  /** P2-08: A committed decision leaves the inline proposal list at once; a failed readback cannot revive it. */
  const settleProposal = (noteId: string, revisionId: string): void => {
    setNotes((prev) =>
      prev.map((n) => (n.note_id === noteId ? { ...n, pending_proposals: n.pending_proposals.filter((p) => p.revision_id !== revisionId) } : n)),
    );
  };

  const handleApprove = async (note: MemoryNote, revision: MemoryRevision): Promise<boolean> => {
    setMutationError(null);
    const res = await approveMemoryRevision(revision.revision_id, {
      expected_lock_version: note.lock_version,
      expected_disposition: revision.disposition,
    });
    if (res.ok) {
      setStatusMessage("Approved proposal revision.");
      settleProposal(note.note_id, revision.revision_id);
      loadNotes(false);
      return true;
    }
    setMutationError(formatApiError(res.error, "Approve proposal failed"));
    return false;
  };

  const handleReject = async (note: MemoryNote, revision: MemoryRevision): Promise<boolean> => {
    setMutationError(null);
    const res = await rejectMemoryRevision(revision.revision_id, {
      expected_lock_version: note.lock_version,
      expected_disposition: revision.disposition,
    });
    if (res.ok) {
      setStatusMessage("Rejected proposal revision.");
      settleProposal(note.note_id, revision.revision_id);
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
    // One slot per note whose history was opened; bounded by the notes and cleared by cancelReads().
    const reads = revisionReads.get(noteId) ?? createLatest(currentArchiveReadEpoch);
    revisionReads.set(noteId, reads);
    let page: LoadedRevisionsPage | null = null;
    await reads.run(
      "Failed to load revision history",
      (signal) => fetchMemoryNoteRevisions(noteId, cursor == null ? {} : { cursor }, signal),
      (res) => {
        if (res.ok) {
          page = {
            revisions: res.data.revisions,
            hasMore: res.data.has_more,
            nextCursor: res.data.next_cursor ?? null,
          };
        } else {
          setMutationError(res.message);
        }
      },
    );
    return page;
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
      onVisibleTurnChange={(turnSeq) => {
        visibleTurnSeq = turnSeq;
      }}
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
