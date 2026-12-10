import type { JSX } from "@solidjs/web";
import { useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, For, onSettled, Show } from "solid-js";
import {
  approveMemoryRevision,
  editMemoryNote,
  fetchMemoryNotes,
  fetchSessions,
  fetchSessionTurns,
  formatApiError,
  quarantineTurn,
  rejectMemoryRevision,
  supersedeMemoryNote,
  toggleMemoryPin,
} from "../lib/portal-api.ts";
import type { ArchivedSession, ArchivedTurn, MemoryNote, SearchTurnHit } from "../lib/portal-schemas.ts";
import { Markdown } from "../lib/safe-markdown.tsx";
import { SearchSnippet } from "../lib/search-snippet.tsx";
import { createVirtualList } from "../lib/virtualizer.ts";
import { Segmented, Tabs, TabsPanel, UnderlineTabList } from "../primitives/tabs.tsx";
import { Icon } from "../shell/icons.tsx";
import { DreamingMemoryView } from "./dreaming-memory.tsx";

const LENSES = [
  { value: "focused", label: "Focused" },
  { value: "trace", label: "Trace" },
  { value: "skim", label: "Skim" },
] as const;
type Lens = (typeof LENSES)[number]["value"];

const HARNESS_OPTIONS = ["codex", "claude", "omp", "pi", "opencode", "dsh"] as const;
const OUTCOME_OPTIONS = ["active", "succeeded", "failed", "aborted", "unknown"] as const;

export interface SessionsMemoryViewProps {
  readonly sessions: readonly ArchivedSession[];
  readonly turnHits: readonly SearchTurnHit[];
  readonly turns: readonly ArchivedTurn[];
  readonly selectedSession: ArchivedSession | null;
  readonly notes: readonly MemoryNote[];
  readonly loadingSessions: boolean;
  readonly loadingTurns: boolean;
  readonly loadingNotes: boolean;
  readonly error: string | null;
  readonly statusMessage: string | null;
  readonly onSelectSession: (sessionId: string, incarnation?: number, turnSeq?: number) => void;
  readonly onQuarantineTurn: (turn: ArchivedTurn) => void;
  readonly onPinNote: (noteId: string, pinned: boolean) => void;
  readonly onApproveRevision: (revisionId: string) => void;
  readonly onRejectRevision: (revisionId: string) => void;
  readonly onEditNote: (noteId: string, payload: { readonly title: string; readonly summary_line: string; readonly body_markdown: string }) => void;
  readonly onSupersedeNote: (noteId: string, byNoteId: string) => void;
}

export function SessionsMemoryView(props: SessionsMemoryViewProps): JSX.Element {
  const [search, setSearch] = useSearchParams();
  const rightView = (): "transcript" | "memory" => (search["view"] === "memory" ? "memory" : "transcript");
  const lens = (): Lens => {
    const raw = search["lens"];
    return raw === "trace" || raw === "skim" ? raw : "focused";
  };
  const query = (): string => (typeof search["q"] === "string" ? search["q"] : "");
  const harness = (): string => (typeof search["harness"] === "string" ? search["harness"] : "");
  const outcome = (): string => (typeof search["outcome"] === "string" ? search["outcome"] : "");
  const branch = (): string => (typeof search["branch"] === "string" ? search["branch"] : "");
  const highlightTurn = (): number | null => {
    const raw = Number(search["turn"]);
    return Number.isInteger(raw) && raw > 0 ? raw : null;
  };
  const selectedNoteId = (): string | null => (typeof search["note"] === "string" ? search["note"] : null);

  const sessionMap = createMemo(() => new Map(props.sessions.map((s) => [s.session_id, s])));
  const sessionKeys = createMemo(() => props.sessions.map((s) => s.session_id));

  const sessionList = createVirtualList({
    keys: sessionKeys,
    estimateSize: () => 68,
  });

  const visibleTurns = createMemo(() => {
    const all = props.turns;
    if (lens() === "trace") return all;
    if (lens() === "skim") return all.filter((t) => t.role === "user" || t.role === "assistant");
    return all.filter((t) => t.role !== "compaction");
  });

  const tabs = [
    { value: "transcript", label: "Transcript Reader" },
    { value: "memory", label: "Team Dreaming Memory" },
  ] as const;

  return (
    <main class="grid min-h-0 min-w-0 flex-1 grid-cols-1 lg:grid-cols-[360px_1fr]">
      {/* Left Column: Search + Filters + Virtualized Session Explorer */}
      <section aria-label="Team sessions" class="flex min-h-0 flex-col border-r border-hairline bg-surface">
        <div class="flex min-h-[52px] items-center border-b border-hairline px-lg">
          <div class="relative flex w-full items-center">
            <Icon name="search" size={14} class="pointer-events-none absolute left-sm text-ink-secondary" />
            <input
              type="search"
              aria-label="Search team sessions, files, decisions"
              placeholder="Search team sessions, files, decisions…"
              value={query()}
              class="min-h-9 w-full rounded-sm border border-hairline bg-canvas pl-8 pr-sm text-body-sm text-on-surface placeholder:text-ink-secondary focus:border-primary focus:outline-none"
              onInput={(e) => setSearch({ q: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
            />
          </div>
        </div>

        <div class="flex flex-wrap items-center justify-between gap-xs border-b border-hairline bg-code-well px-lg py-xs">
          <div class="flex flex-wrap items-center gap-xs">
            <select
              aria-label="Filter by harness"
              value={harness()}
              class="min-h-8 rounded-xs border border-hairline bg-canvas px-xs text-label-xs text-on-surface"
              onChange={(e) => setSearch({ harness: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
            >
              <option value="">Harness</option>
              <For each={HARNESS_OPTIONS}>{(h) => <option value={h}>{h}</option>}</For>
            </select>
            <select
              aria-label="Filter by outcome"
              value={outcome()}
              class="min-h-8 rounded-xs border border-hairline bg-canvas px-xs text-label-xs text-on-surface"
              onChange={(e) => setSearch({ outcome: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
            >
              <option value="">Outcome</option>
              <For each={OUTCOME_OPTIONS}>{(o) => <option value={o}>{o}</option>}</For>
            </select>
            <input
              type="text"
              aria-label="Filter by branch"
              placeholder="branch"
              value={branch()}
              class="min-h-8 w-24 rounded-xs border border-hairline bg-canvas px-xs font-mono text-mono-xs text-on-surface placeholder:text-ink-secondary"
              onInput={(e) => setSearch({ branch: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
            />
          </div>
          <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
            {String(props.sessions.length)} sessions
          </span>
        </div>

        {/* Safe Offset-Span FTS Turn Hits (when searching) */}
        <Show when={props.turnHits.length > 0}>
          <div class="max-h-60 overflow-y-auto border-b border-hairline bg-code-well/60">
            <div class="px-lg py-xs font-mono text-mono-xs uppercase text-ink-secondary">
              FTS Turn Matches ({String(props.turnHits.length)})
            </div>
            <ul class="divide-y divide-hairline">
              <For each={props.turnHits}>
                {(hit) => (
                  <li>
                    <button
                      type="button"
                      class="flex w-full flex-col gap-xs px-lg py-sm text-left hover:bg-surface-float"
                      onClick={() => {
                        setSearch({ view: "transcript", session: hit.session_id, incarnation: String(hit.incarnation_seq), turn: String(hit.turn_seq) });
                        props.onSelectSession(hit.session_id, hit.incarnation_seq, hit.turn_seq);
                      }}
                    >
                      <div class="flex items-baseline justify-between gap-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
                        <span class="text-primary">{hit.session_id.slice(0, 8)} #t{String(hit.turn_seq)}</span>
                        <span>{hit.harness_kind ?? hit.role}</span>
                      </div>
                      <p class="text-body-sm text-on-surface">
                        <SearchSnippet text={hit.snippet.text} spans={hit.snippet.match_spans} />
                      </p>
                    </button>
                  </li>
                )}
              </For>
            </ul>
          </div>
        </Show>

        {/* Virtualized Session List */}
        <div ref={sessionList.scrollRef} class="min-h-0 flex-1 overflow-y-auto">
          <Show when={!props.loadingSessions} fallback={<p role="status" class="p-lg text-body-sm text-ink-secondary">Searching archive…</p>}>
            <Show
              when={props.sessions.length > 0}
              fallback={<p class="p-lg text-body-sm text-ink-secondary">No archived sessions match your filters.</p>}
            >
              <div class="relative w-full" style={{ height: `${String(sessionList.totalSize())}px` }}>
                <div class="absolute inset-x-0 top-0 divide-y divide-hairline" style={{ transform: `translateY(${String(sessionList.offsetTop())}px)` }}>
                  <For each={sessionList.visibleKeys()}>
                    {(sessionId) => {
                      const session = (): ArchivedSession | undefined => sessionMap().get(sessionId);
                      const active = (): boolean => props.selectedSession?.session_id === sessionId;
                      return (
                        <Show when={session()}>
                          {(item) => (
                            <button
                              type="button"
                              class={[
                                "flex min-h-[68px] w-full flex-col justify-center gap-xs px-lg py-md text-left transition-colors duration-spring ease-spring",
                                active() ? "bg-surface-float text-on-surface" : "hover:bg-code-well",
                              ]}
                              onClick={() => {
                                setSearch({ view: "transcript", session: item().session_id, incarnation: String(item().incarnation_seq ?? 1), turn: undefined });
                                props.onSelectSession(item().session_id, item().incarnation_seq);
                              }}
                            >
                              <div class="flex items-baseline justify-between gap-sm">
                                <span class={["truncate text-label-md text-on-surface", { "font-semibold": active() }]}>
                                  {item().title ?? item().native_session_id}
                                </span>
                                <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
                                  {String(item().turn_count)}t
                                </span>
                              </div>
                              <div class="flex items-center justify-between gap-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
                                <span>
                                  {item().member_name ?? "Member"} · <span class="text-primary">{item().harness_kind}</span>
                                </span>
                                <span>{item().git_branch ?? item().outcome ?? "archive"}</span>
                              </div>
                            </button>
                          )}
                        </Show>
                      );
                    }}
                  </For>
                </div>
              </div>
            </Show>
          </Show>
        </div>
      </section>

      {/* Right Column: Transcript Reader & Team Dreaming Memory */}
      <section aria-label="Memory and transcript reader" class="flex min-h-0 min-w-0 flex-col bg-canvas">
        <Tabs
          value={rightView()}
          onValueChange={(next: string | null) => {
            if (next === "transcript" || next === "memory") setSearch({ view: next === "transcript" ? undefined : next });
          }}
          class="flex min-h-0 flex-1 flex-col"
        >
          <header class="frosted-md flex min-h-[52px] items-center justify-between gap-lg border-b border-hairline bg-surface/80 px-xl">
            <UnderlineTabList label="Session view" items={tabs} />
            <Segmented
              label="Reading lens"
              items={LENSES}
              value={lens()}
              onChange={(next) => setSearch({ lens: next === "focused" ? undefined : next })}
            />
          </header>

          <Show when={props.error}>
            {(msg) => <p role="alert" class="mx-xl mt-md rounded bg-rose-tint p-md text-body-sm text-rose milled-bevel">{msg()}</p>}
          </Show>

          <div class="min-h-0 flex-1 overflow-y-auto">
            <TabsPanel value="transcript" class="mx-auto flex w-full max-w-[760px] flex-col gap-lg px-xl py-xl" data-lens={lens()}>
              <Show
                when={props.selectedSession}
                fallback={<p class="text-body-sm text-ink-secondary">Select an archived session from the left browser or click a Memory citation.</p>}
              >
                {(sess) => (
                  <>
                    <div class="flex items-baseline justify-between gap-md border-b border-hairline pb-sm">
                      <div class="min-w-0">
                        <h1 class="truncate text-title-md text-on-surface">{sess().title ?? sess().native_session_id}</h1>
                        <p class="mt-xs font-mono text-mono-xs tabular-nums text-ink-secondary">
                          {sess().member_name ?? "Member"} · {sess().harness_kind} · inc {String(sess().incarnation_seq ?? 1)} · {sess().git_branch ?? "detached"}
                        </p>
                      </div>
                      <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">{sess().outcome ?? "unknown"}</span>
                    </div>

                    <Show when={props.statusMessage}>
                      {(msg) => <p role="status" class="rounded bg-surface-float px-md py-sm text-label-sm text-on-surface milled-bevel">{msg()}</p>}
                    </Show>

                    <Show when={!props.loadingTurns} fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading transcript…</p>}>
                      <div class="flex flex-col gap-lg">
                        <For each={visibleTurns()} fallback={<p class="text-body-sm text-ink-secondary">No visible turns under the current lens.</p>}>
                          {(turn) => {
                            const highlighted = (): boolean => highlightTurn() === turn.turn_seq;
                            return (
                              <article
                                id={`turn-${String(turn.turn_seq)}`}
                                class={[
                                  "flex flex-col gap-xs rounded p-md",
                                  highlighted() ? "bg-surface-float milled-bevel ring-1 ring-primary" : "bg-surface/60 border border-hairline",
                                ]}
                              >
                                <div class="flex items-baseline justify-between gap-sm">
                                  <div class="flex items-baseline gap-sm font-mono text-mono-xs tabular-nums">
                                    <span class="font-semibold text-on-surface">
                                      #{String(turn.turn_seq)} · {turn.role}
                                    </span>
                                    <Show when={turn.tool_name}>{(tool) => <span class="text-primary">{tool()}</span>}</Show>
                                    <Show when={turn.is_imported_seed}>
                                      <span class="text-ink-muted">imported seed</span>
                                    </Show>
                                  </div>
                                  <Show when={!turn.is_quarantined}>
                                    <button
                                      type="button"
                                      class="min-h-8 rounded-xs px-sm font-mono text-mono-xs text-rose hover:bg-rose-tint"
                                      onClick={() => props.onQuarantineTurn(turn)}
                                    >
                                      Quarantine
                                    </button>
                                  </Show>
                                </div>
                                <Show
                                  when={!turn.is_quarantined}
                                  fallback={<p class="font-mono text-mono-xs text-ink-secondary">Turn quarantined and redacted from all archive read paths.</p>}
                                >
                                  <div class="md-body text-body-sm text-on-surface/90">
                                    <Markdown source={turn.content_text} blockKey={`arch:${turn.turn_id}`} />
                                  </div>
                                </Show>
                              </article>
                            );
                          }}
                        </For>
                      </div>
                    </Show>
                  </>
                )}
              </Show>
            </TabsPanel>

            <TabsPanel value="memory">
              <DreamingMemoryView
                notes={props.notes}
                loading={props.loadingNotes}
                selectedNoteId={selectedNoteId()}
                statusMessage={props.statusMessage}
                onOpenCitation={(sessionId, incarnation, turnSeq) => {
                  setSearch({ view: undefined, session: sessionId, incarnation: String(incarnation), turn: String(turnSeq) });
                  props.onSelectSession(sessionId, incarnation, turnSeq);
                }}
                onPin={props.onPinNote}
                onApprove={props.onApproveRevision}
                onReject={props.onRejectRevision}
                onEdit={props.onEditNote}
                onSupersede={props.onSupersedeNote}
              />
            </TabsPanel>
          </div>
        </Tabs>
      </section>
    </main>
  );
}

export default function SessionsPage(): JSX.Element {
  const [search] = useSearchParams();
  const [sessions, setSessions] = createSignal<readonly ArchivedSession[]>([]);
  const [turnHits, setTurnHits] = createSignal<readonly SearchTurnHit[]>([]);
  const [turns, setTurns] = createSignal<readonly ArchivedTurn[]>([]);
  const [selectedSession, setSelectedSession] = createSignal<ArchivedSession | null>(null);
  const [notes, setNotes] = createSignal<readonly MemoryNote[]>([]);
  const [loadingSessions, setLoadingSessions] = createSignal(true);
  const [loadingTurns, setLoadingTurns] = createSignal(false);
  const [loadingNotes, setLoadingNotes] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const [statusMessage, setStatusMessage] = createSignal<string | null>(null);
  let turnsController: AbortController | null = null;

  const loadTurns = (sessionId: string, incarnation?: number): void => {
    turnsController?.abort();
    const controller = new AbortController();
    turnsController = controller;
    setLoadingTurns(true);
    void fetchSessionTurns(sessionId, incarnation, controller.signal).then((res) => {
      if (controller.signal.aborted) return;
      setLoadingTurns(false);
      if (res.ok) {
        setSelectedSession(res.data.session);
        setTurns(res.data.turns);
      } else {
        setError(formatApiError(res.error, "Failed to load transcript"));
      }
    });
  };

  const loadNotes = (signal?: AbortSignal): void => {
    setLoadingNotes(true);
    void fetchMemoryNotes(signal).then((res) => {
      if (signal?.aborted) return;
      setLoadingNotes(false);
      if (res.ok) setNotes(res.data.notes);
    });
  };

  createEffect(
    () => [search["q"], search["harness"], search["outcome"], search["branch"]] as const,
    () => {
      const controller = new AbortController();
      setLoadingSessions(true);
      setError(null);
      const q = typeof search["q"] === "string" ? search["q"] : undefined;
      const harness = typeof search["harness"] === "string" ? search["harness"] : undefined;
      const outcome = typeof search["outcome"] === "string" ? search["outcome"] : undefined;
      const branch = typeof search["branch"] === "string" ? search["branch"] : undefined;
      void fetchSessions(
        {
          ...(q === undefined ? {} : { query: q }),
          ...(harness === undefined ? {} : { harness }),
          ...(outcome === undefined ? {} : { outcome }),
          ...(branch === undefined ? {} : { branch }),
        },
        controller.signal,
      ).then((res) => {
        if (controller.signal.aborted) return;
        setLoadingSessions(false);
        if (res.ok) {
          setSessions(res.data.sessions);
          setTurnHits(res.data.turn_hits);
          const urlSession = typeof search["session"] === "string" ? search["session"] : undefined;
          const first = urlSession ?? res.data.sessions[0]?.session_id;
          if (first !== undefined && selectedSession()?.session_id !== first) {
            const inc = Number(search["incarnation"]);
            loadTurns(first, Number.isInteger(inc) && inc > 0 ? inc : undefined);
          }
        } else {
          setError(formatApiError(res.error, "Archive query failed"));
        }
      });
      return () => controller.abort();
    },
  );

  onSettled(() => {
    const controller = new AbortController();
    loadNotes(controller.signal);
    return () => {
      controller.abort();
      turnsController?.abort();
    };
  });

  const handleQuarantine = (turn: ArchivedTurn): void => {
    setStatusMessage(null);
    void quarantineTurn({ turn_id: turn.turn_id, reason: "Operator quarantine from Session Explorer" }).then((res) => {
      if (res.ok) {
        setTurns((prev) => prev.map((t) => (t.turn_id === turn.turn_id ? { ...t, is_quarantined: true, content_text: "" } : t)));
        setStatusMessage(`Quarantined turn #${String(turn.turn_seq)}.`);
      } else {
        setStatusMessage("Quarantine failed.");
      }
    });
  };

  const handlePin = (noteId: string, pinned: boolean): void => {
    void toggleMemoryPin(noteId, pinned).then((res) => {
      if (res.ok) {
        setNotes((prev) => prev.map((n) => (n.note_id === noteId ? { ...n, pinned } : n)));
        setStatusMessage(pinned ? "Memory note pinned." : "Memory note unpinned.");
      }
    });
  };

  const handleApprove = (revisionId: string): void => {
    void approveMemoryRevision(revisionId).then((res) => {
      if (res.ok) {
        setStatusMessage("Approved proposal revision.");
        loadNotes();
      }
    });
  };

  const handleReject = (revisionId: string): void => {
    void rejectMemoryRevision(revisionId).then((res) => {
      if (res.ok) {
        setStatusMessage("Rejected proposal revision.");
        loadNotes();
      }
    });
  };

  const handleEdit = (noteId: string, payload: { readonly title: string; readonly summary_line: string; readonly body_markdown: string }): void => {
    void editMemoryNote(noteId, payload).then((res) => {
      if (res.ok) {
        setStatusMessage("Saved new human-verified memory revision.");
        loadNotes();
      }
    });
  };

  const handleSupersede = (noteId: string, byNoteId: string): void => {
    void supersedeMemoryNote(noteId, byNoteId).then((res) => {
      if (res.ok) {
        setStatusMessage("Marked note as superseded.");
        loadNotes();
      }
    });
  };

  return (
    <SessionsMemoryView
      sessions={sessions()}
      turnHits={turnHits()}
      turns={turns()}
      selectedSession={selectedSession()}
      notes={notes()}
      loadingSessions={loadingSessions()}
      loadingTurns={loadingTurns()}
      loadingNotes={loadingNotes()}
      error={error()}
      statusMessage={statusMessage()}
      onSelectSession={(sessionId, incarnation) => loadTurns(sessionId, incarnation)}
      onQuarantineTurn={handleQuarantine}
      onPinNote={handlePin}
      onApproveRevision={handleApprove}
      onRejectRevision={handleReject}
      onEditNote={handleEdit}
      onSupersedeNote={handleSupersede}
    />
  );
}
