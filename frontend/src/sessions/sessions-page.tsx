import type { JSX } from "@solidjs/web";
import { useLocation, useNavigate, useParams, useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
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
import { Markdown } from "../lib/safe-markdown.tsx";
import { SearchSnippet } from "../lib/search-snippet.tsx";
import { createVirtualList, type VirtualList } from "../lib/virtualizer.ts";
import { Segmented, Tabs, TabsPanel, UnderlineTabList } from "../primitives/tabs.tsx";
import { Icon } from "../shell/icons.tsx";
import { DreamingMemoryView, type EditNotePayload } from "./dreaming-memory.tsx";

const LENSES = [
  { value: "focused", label: "Focused" },
  { value: "trace", label: "Trace" },
  { value: "skim", label: "Skim" },
] as const;
type Lens = (typeof LENSES)[number]["value"];

const HARNESS_OPTIONS = ["codex", "claude", "omp", "pi", "opencode", "dsh"] as const;
const OUTCOME_OPTIONS = ["active", "succeeded", "failed", "aborted", "unknown"] as const;

function parseTurnHash(hash: string): number | null {
  const match = /^#turn-(\d+)$/.exec(hash);
  if (match === null) return null;
  const n = Number(match[1]);
  return Number.isInteger(n) && n > 0 ? n : null;
}

function SessionListRow(props: {
  readonly item: ArchivedSession;
  readonly active: boolean;
  readonly list: VirtualList;
  readonly onSelect: (item: ArchivedSession) => void;
}): JSX.Element {
  let rowEl: HTMLDivElement | undefined;
  let contentEl: HTMLDivElement | undefined;
  onSettled(() => (rowEl === undefined || contentEl === undefined ? undefined : props.list.observeRow(rowEl, contentEl, props.item.session_id)));
  return (
    <div ref={rowEl} data-row-key={props.item.session_id}>
      <div ref={contentEl}>
        <button
          type="button"
          class={[
            "flex min-h-[68px] w-full flex-col justify-center gap-xs px-lg py-md text-left transition-colors duration-spring ease-spring",
            props.active ? "bg-surface-float text-on-surface" : "hover:bg-code-well",
          ]}
          onClick={() => props.onSelect(props.item)}
        >
          <div class="flex items-baseline justify-between gap-sm">
            <span class={["truncate text-label-md text-on-surface", { "font-semibold": props.active }]}>
              {props.item.title ?? props.item.native_session_id}
            </span>
            <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
              {String(props.item.turn_count)}t
            </span>
          </div>
          <div class="flex flex-wrap items-center justify-between gap-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
            <span>
              {props.item.member_name ?? "Member"} · <span class="text-primary">{props.item.harness_kind}</span>
              {props.item.incarnation_seq !== undefined && props.item.incarnation_seq > 1 ? ` · inc ${String(props.item.incarnation_seq)}` : ""}
            </span>
            <span>{props.item.git_branch ?? props.item.outcome ?? "archive"}</span>
          </div>
        </button>
      </div>
    </div>
  );
}

export interface SessionsMemoryViewProps {
  readonly sessions: readonly ArchivedSession[];
  readonly turnHits: readonly SearchTurnHit[];
  readonly turns: readonly ArchivedTurn[];
  readonly selectedSession: ArchivedSession | null;
  readonly notes: readonly MemoryNote[];
  readonly projects?: readonly ProjectSummary[];
  readonly members?: readonly MemberSummary[];
  readonly hasMoreSessions?: boolean;
  readonly hasMoreTurnHits?: boolean;
  readonly hasOlderTurns?: boolean;
  readonly hasNewerTurns?: boolean;
  readonly hasMoreNotes?: boolean;
  readonly loadingSessions: boolean;
  readonly loadingTurns: boolean;
  readonly loadingNotes: boolean;
  readonly error: string | null;
  readonly statusMessage: string | null;
  readonly mutationError?: string | null;
  readonly highlightTurnSeq?: number | null;
  readonly onSelectSession: (sessionId: string, incarnation?: number, turnSeq?: number) => void;
  readonly onLoadMoreSessions?: () => void;
  readonly onLoadMoreTurnHits?: () => void;
  readonly onLoadOlderTurns?: () => void;
  readonly onLoadNewerTurns?: () => void;
  readonly onLoadMoreNotes?: () => void;
  readonly onQuarantineTurn: (turn: ArchivedTurn) => void;
  readonly onPinNote: (note: MemoryNote, pinned: boolean) => Promise<boolean> | boolean | undefined;
  readonly onApproveRevision: (note: MemoryNote, revision: MemoryRevision) => Promise<boolean> | boolean | undefined;
  readonly onRejectRevision: (note: MemoryNote, revision: MemoryRevision) => Promise<boolean> | boolean | undefined;
  readonly onEditNote: (noteId: string, payload: EditNotePayload) => Promise<boolean> | boolean | undefined;
  readonly onSupersedeNote: (note: MemoryNote, byNoteId: string) => Promise<boolean> | boolean | undefined;
  readonly onLoadRevisions?: (noteId: string) => Promise<readonly MemoryRevision[]>;
}

export function SessionsMemoryView(props: SessionsMemoryViewProps): JSX.Element {
  const [search, setSearch] = useSearchParams();
  const location = useLocation();
  const rightView = (): "transcript" | "memory" => (search["view"] === "memory" ? "memory" : "transcript");
  const lens = (): Lens => {
    const raw = search["lens"];
    return raw === "trace" || raw === "skim" ? raw : "focused";
  };
  const query = (): string => (typeof search["q"] === "string" ? search["q"] : "");
  const projectFilter = (): string => (typeof search["project"] === "string" ? search["project"] : "");
  const authorFilter = (): string => (typeof search["author"] === "string" ? search["author"] : "");
  const harness = (): string => (typeof search["harness"] === "string" ? search["harness"] : "");
  const outcome = (): string => (typeof search["outcome"] === "string" ? search["outcome"] : "");
  const branch = (): string => (typeof search["branch"] === "string" ? search["branch"] : "");
  const highlightTurn = (): number | null => {
    if (props.highlightTurnSeq !== undefined) return props.highlightTurnSeq;
    const hashTurn = parseTurnHash(location.hash);
    if (hashTurn !== null) return hashTurn;
    const raw = Number(search["turn"]);
    return Number.isInteger(raw) && raw > 0 ? raw : null;
  };
  const selectedNoteId = (): string | null => (typeof search["note"] === "string" ? search["note"] : null);

  const sessionMap = createMemo(() => new Map(props.sessions.map((s) => [s.session_id, s])));
  const sessionKeys = createMemo(() => props.sessions.map((s) => s.session_id));

  // P2-09: Measured variable-height virtualized session list with scroll restoration.
  const listScrollKey = "scroll:sessions-list";
  let listEl: HTMLDivElement | undefined;
  let readerEl: HTMLDivElement | undefined;

  const sessionList = createVirtualList({
    keys: sessionKeys,
    estimateSize: () => 74,
  });

  // Restore/persist left session list scroll position across route switches.
  onSettled(() => {
    const saved = Number(readPreference(listScrollKey));
    if (listEl !== undefined && Number.isFinite(saved) && saved > 0) listEl.scrollTop = saved;
    return () => {
      if (listEl !== undefined) writePreference(listScrollKey, listEl.scrollTop > 0 ? String(Math.round(listEl.scrollTop)) : null);
    };
  });

  // P2-01: Keep the exact cited turn visible even under Skim lens or when quarantined/tombstoned!
  const visibleTurns = createMemo(() => {
    const all = props.turns;
    const cited = highlightTurn();
    if (lens() === "trace") return all;
    if (lens() === "skim") {
      return all.filter((t) => t.turn_seq === cited || t.role === "user" || t.role === "assistant");
    }
    return all.filter((t) => t.turn_seq === cited || t.role !== "compaction");
  });

  // P2-01 & P2-09: Scroll & focus the exact cited turn ONLY after it mounts;
  // otherwise restore per-session/incarnation scroll position.
  const readerScrollKey = (): string | null => {
    const s = props.selectedSession;
    return s === null ? null : `scroll:archive:${s.session_id}:${String(s.incarnation_seq ?? 1)}`;
  };

  createEffect(
    () => [props.selectedSession?.session_id, props.selectedSession?.incarnation_seq, highlightTurn(), visibleTurns().length, props.loadingTurns] as const,
    ([sid, , cited, count, loading]) => {
      if (sid === undefined || loading || count === 0) return;
      if (cited !== null) {
        queueMicrotask(() => {
          const targetEl = document.getElementById(`turn-${String(cited)}`);
          if (targetEl !== null) {
            targetEl.scrollIntoView({ block: "center" });
            targetEl.focus({ preventScroll: true });
          }
        });
      } else {
        const key = readerScrollKey();
        if (key !== null && readerEl !== undefined) {
          const saved = Number(readPreference(key));
          if (Number.isFinite(saved) && saved > 0) readerEl.scrollTop = saved;
        }
      }
    },
  );

  const tabs = [
    { value: "transcript", label: "Transcript Reader" },
    { value: "memory", label: "Team Dreaming Memory" },
  ] as const;

  return (
    <main class="grid min-h-0 min-w-0 flex-1 grid-cols-1 lg:grid-cols-[360px_1fr]">
      {/* Left Column: Search + Filters + Measured Virtualized Session Explorer */}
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
            <Show when={(props.projects?.length ?? 0) > 0}>
              <select
                aria-label="Filter by project"
                value={projectFilter()}
                class="min-h-8 rounded-xs border border-hairline bg-canvas px-xs text-label-xs text-on-surface"
                onChange={(e) => setSearch({ project: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
              >
                <option value="">Project</option>
                <For each={props.projects ?? []}>{(p) => <option value={p.id}>{p.name}</option>}</For>
              </select>
            </Show>
            <Show when={(props.members?.length ?? 0) > 0}>
              <select
                aria-label="Filter by member"
                value={authorFilter()}
                class="min-h-8 rounded-xs border border-hairline bg-canvas px-xs text-label-xs text-on-surface"
                onChange={(e) => setSearch({ author: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
              >
                <option value="">Member</option>
                <For each={props.members ?? []}>{(m) => <option value={m.id}>{m.display_name}</option>}</For>
              </select>
            </Show>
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
            {String(props.sessions.length)} sessions{props.hasMoreSessions === true ? "+" : ""}
          </span>
        </div>

        {/* Safe Offset-Span FTS Turn Hits (when searching) */}
        <Show when={props.turnHits.length > 0}>
          <div class="max-h-60 overflow-y-auto border-b border-hairline bg-code-well/60">
            <div class="flex items-center justify-between px-lg py-xs font-mono text-mono-xs uppercase text-ink-secondary">
              <span>FTS Turn Matches ({String(props.turnHits.length)})</span>
              <Show when={props.hasMoreTurnHits === true && props.onLoadMoreTurnHits !== undefined}>
                <button type="button" class="text-primary hover:underline" onClick={() => props.onLoadMoreTurnHits?.()}>
                  Load more hits
                </button>
              </Show>
            </div>
            <ul class="divide-y divide-hairline">
              <For each={props.turnHits}>
                {(hit) => (
                  <li>
                    <button
                      type="button"
                      class="flex w-full flex-col gap-xs px-lg py-sm text-left hover:bg-surface-float"
                      onClick={() => props.onSelectSession(hit.session_id, hit.incarnation_seq, hit.turn_seq)}
                    >
                      <div class="flex items-baseline justify-between gap-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
                        <span class="text-primary">
                          {hit.session_id.slice(0, 8)} inc {String(hit.incarnation_seq)} #t{String(hit.turn_seq)}
                        </span>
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

        {/* Measured Variable-Height Virtualized Session List */}
        <div
          ref={(el) => {
            listEl = el;
            sessionList.scrollRef(el);
          }}
          class="min-h-0 flex-1 overflow-y-auto"
        >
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
                            <SessionListRow
                              item={item()}
                              active={active()}
                              list={sessionList}
                              onSelect={(chosen) => props.onSelectSession(chosen.session_id, chosen.incarnation_seq ?? 1)}
                            />
                          )}
                        </Show>
                      );
                    }}
                  </For>
                </div>
              </div>
              <Show when={props.hasMoreSessions === true && props.onLoadMoreSessions !== undefined}>
                <div class="flex justify-center border-t border-hairline p-md">
                  <button
                    type="button"
                    class="min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary"
                    onClick={() => props.onLoadMoreSessions?.()}
                  >
                    Load more sessions
                  </button>
                </div>
              </Show>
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

          <div
            ref={readerEl}
            class="min-h-0 flex-1 overflow-y-auto"
            onScroll={(e) => {
              const key = readerScrollKey();
              if (key !== null) writePreference(key, e.currentTarget.scrollTop > 0 ? String(Math.round(e.currentTarget.scrollTop)) : null);
            }}
          >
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

                    <Show when={props.mutationError}>
                      {(msg) => <p role="alert" class="rounded bg-rose-tint px-md py-sm text-label-sm text-rose milled-bevel">{msg()}</p>}
                    </Show>
                    <Show when={props.statusMessage}>
                      {(msg) => <p role="status" class="rounded bg-surface-float px-md py-sm text-label-sm text-on-surface milled-bevel">{msg()}</p>}
                    </Show>

                    <Show when={props.hasOlderTurns === true && props.onLoadOlderTurns !== undefined}>
                      <div class="flex justify-center">
                        <button
                          type="button"
                          class="min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary"
                          onClick={() => props.onLoadOlderTurns?.()}
                        >
                          Load earlier turns
                        </button>
                      </div>
                    </Show>

                    <Show when={!props.loadingTurns} fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading transcript…</p>}>
                      <div class="flex flex-col gap-lg">
                        <For each={visibleTurns()} fallback={<p class="text-body-sm text-ink-secondary">No visible turns under the current lens.</p>}>
                          {(turn) => {
                            const highlighted = (): boolean => highlightTurn() === turn.turn_seq;
                            return (
                              <article
                                id={`turn-${String(turn.turn_seq)}`}
                                tabindex={highlighted() ? -1 : undefined}
                                data-highlighted={highlighted() ? "true" : "false"}
                                class={[
                                  "flex flex-col gap-xs rounded p-md outline-none focus:ring-2 focus:ring-primary",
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

                    <Show when={props.hasNewerTurns === true && props.onLoadNewerTurns !== undefined}>
                      <div class="flex justify-center">
                        <button
                          type="button"
                          class="min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary"
                          onClick={() => props.onLoadNewerTurns?.()}
                        >
                          Load later turns
                        </button>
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
                errorMessage={props.mutationError ?? null}
                hasMore={props.hasMoreNotes === true}
                {...(props.onLoadMoreNotes === undefined ? {} : { onLoadMore: props.onLoadMoreNotes })}
                onOpenCitation={(sessionId, incarnation, turnSeq) => props.onSelectSession(sessionId, incarnation, turnSeq)}
                onPin={props.onPinNote}
                onApprove={props.onApproveRevision}
                onReject={props.onRejectRevision}
                onEdit={props.onEditNote}
                onSupersede={props.onSupersedeNote}
                {...(props.onLoadRevisions === undefined ? {} : { onLoadRevisions: props.onLoadRevisions })}
              />
            </TabsPanel>
          </div>
        </Tabs>
      </section>
    </main>
  );
}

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

  let sessionsController: AbortController | null = null;
  let turnsController: AbortController | null = null;
  let notesController: AbortController | null = null;
  // Monotonic read generation: incrementing on quarantine immediately invalidates any in-flight stale response!
  let archiveReadEpoch = 0;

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
    setLoadingTurns(true);
    setError(null);
    void fetchSessionTurns(
      sessionId,
      {
        ...(incarnation === undefined ? {} : { incarnation }),
        ...(aroundTurn != null && aroundTurn > 0 ? { around_turn: aroundTurn } : {}),
      },
      controller.signal,
    ).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch) return;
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

  const loadSessions = (append: "none" | "sessions" | "turns" = "none"): void => {
    sessionsController?.abort();
    const controller = new AbortController();
    sessionsController = controller;
    const epoch = archiveReadEpoch;
    if (append === "none") setLoadingSessions(true);
    setError(null);
    const filters = currentFilters();
    const cursor = append === "sessions" ? nextSessionsCursor() : null;
    const turnsCursor = append === "turns" ? nextTurnHitsCursor() : null;
    void fetchSessions(
      {
        ...filters,
        ...(cursor === null ? {} : { cursor }),
        ...(turnsCursor === null ? {} : { turns_cursor: turnsCursor }),
      },
      controller.signal,
    ).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch) return;
      setLoadingSessions(false);
      if (res.ok) {
        if (res.data.projects !== undefined) setProjects(res.data.projects);
        if (res.data.members !== undefined) setMembers(res.data.members);
        if (append === "sessions") {
          setSessions((prev) => [...prev, ...res.data.sessions]);
        } else {
          setSessions(res.data.sessions);
        }
        if (append === "turns") {
          setTurnHits((prev) => [...prev, ...res.data.turn_hits]);
        } else {
          setTurnHits(res.data.turn_hits);
        }
        setNextSessionsCursor(res.data.has_more ? (res.data.next_cursor ?? null) : null);
        setNextTurnHitsCursor(res.data.turns_has_more === true ? (res.data.turns_next_cursor ?? null) : null);

        // If URL has no explicit session selected, default to loading the first visible session.
        if (urlSessionId() === null && append === "none") {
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
        loadSessions("none");
      } else {
        searchDebounceTimer = window.setTimeout(() => loadSessions("none"), delay);
      }
      return () => {
        window.clearTimeout(searchDebounceTimer);
        sessionsController?.abort();
      };
    },
  );

  // P2-01: Track URL coordinate changes (including browser Back/Forward) as single selection state!
  createEffect(
    () => [urlSessionId(), urlIncarnation(), urlTurnSeq()] as const,
    ([sid, inc, turn]) => {
      if (sid !== null) {
        loadTurns(sid, inc, turn);
      }
    },
  );

  onSettled(() => {
    loadNotes(false);
    return () => {
      window.clearTimeout(searchDebounceTimer);
      sessionsController?.abort();
      turnsController?.abort();
      notesController?.abort();
    };
  });

  const loadTurnWindow = (direction: "older" | "newer"): void => {
    const sess = selectedSession();
    const list = turns();
    if (sess === null || list.length === 0) return;
    const boundary = direction === "older" ? list[0]?.turn_seq : list.at(-1)?.turn_seq;
    if (boundary === undefined) return;
    turnsController?.abort();
    const controller = new AbortController();
    turnsController = controller;
    const epoch = archiveReadEpoch;
    void fetchSessionTurns(
      sess.session_id,
      {
        incarnation: sess.incarnation_seq ?? 1,
        ...(direction === "older" ? { before_turn: boundary } : { after_turn: boundary }),
      },
      controller.signal,
    ).then((res) => {
      if (controller.signal.aborted || epoch !== archiveReadEpoch) return;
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

  // P1-04: Canonical `turn_ids: [...]` payload + supersede all in-flight archive/memory reads,
  // evict affected hits/turns/derived Dreaming notes immediately from DOM/state, and refetch fresh!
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
        // Supersede any concurrent stale archive/memory requests started before quarantine!
        archiveReadEpoch += 1;
        sessionsController?.abort();
        turnsController?.abort();
        notesController?.abort();

        // Immediately evict quarantined turn content, matching search hits, and affected derivative Dreaming notes!
        setTurns((prev) =>
          prev.map((t) =>
            t.turn_id === turn.turn_id
              ? { ...t, is_quarantined: true, content_text: "", tool_name: null, files_touched: [] }
              : t,
          ),
        );
        setTurnHits((prev) => prev.filter((h) => h.turn_id !== turn.turn_id));
        setNotes((prev) =>
          prev.filter(
            (n) =>
              !(n.current_revision?.citations.some((c) => c.turn_id === turn.turn_id) ?? false) &&
              !n.pending_proposals.some((p) => p.citations.some((c) => c.turn_id === turn.turn_id)),
          ),
        );
        setStatusMessage(`Quarantined turn #${String(turn.turn_seq)} and purged derived views.`);

        // Refetch fresh authoritative projections from Control.
        loadSessions("none");
        loadNotes(false);
        const sess = selectedSession();
        if (sess !== null) loadTurns(sess.session_id, sess.incarnation_seq ?? 1, urlTurnSeq());
      } else {
        setMutationError(formatApiError(res.error, "Quarantine rejected"));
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

  const handleLoadRevisions = async (noteId: string): Promise<readonly MemoryRevision[]> => {
    const res = await fetchMemoryNoteRevisions(noteId);
    if (res.ok) return res.data.revisions;
    setMutationError(formatApiError(res.error, "Failed to load revision history"));
    return [];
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
      onSelectSession={(sid, inc, turn) => navigateToCoordinates(sid, inc, turn)}
      onLoadMoreSessions={() => loadSessions("sessions")}
      onLoadMoreTurnHits={() => loadSessions("turns")}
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
