import type { JSX } from "@solidjs/web";
import { useLocation, useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import type { HarnessKind } from "../lib/protocol.ts";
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
import { Popover, PopoverSurface, PopoverTrigger, createPopoverController } from "../primitives/popover.tsx";
import { SelectPopover } from "../primitives/select-popover.tsx";
import { Segmented, Tabs, TabsPanel, UnderlineTabList } from "../primitives/tabs.tsx";
import { Icon } from "../shell/icons.tsx";
import { profileLabel } from "../workroom/rows.tsx";
import { DreamingMemoryView, type EditNotePayload, type LoadedRevisionsPage } from "./dreaming-memory.tsx";

const LENSES = [
  { value: "focused", label: "Focused" },
  { value: "trace", label: "Trace" },
  { value: "skim", label: "Skim" },
] as const;
type Lens = (typeof LENSES)[number]["value"];

const HARNESS_OPTIONS = ["codex", "claude_code", "copilot", "omp", "pi", "opencode", "dsh"] as const satisfies readonly HarnessKind[];
const OUTCOME_OPTIONS = ["active", "succeeded", "failed", "aborted", "unknown"] as const;
const turnTimeFormat = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", hour12: false });

function relativeSessionAge(iso: string | null | undefined): string | null {
  if (iso == null || iso === "") return null;
  const ms = Date.now() - Date.parse(iso);
  if (!Number.isFinite(ms)) return null;
  if (ms < 60_000) return "now";
  const mins = Math.floor(ms / 60_000);
  if (mins < 60) return `${String(mins)}m`;
  const hrs = Math.floor(mins / 60);
  if (hrs < 24) return `${String(hrs)}h`;
  const days = Math.floor(hrs / 24);
  if (days < 7) return `${String(days)}d`;
  return `${String(Math.floor(days / 7))}w`;
}

function turnSpeakerLabel(turn: ArchivedTurn, session: ArchivedSession): string {
  if (turn.role === "user") return `Human · ${session.member_name ?? "Member"}`;
  if (turn.role === "assistant") return `Agent · ${profileLabel(session.harness_kind)}`;
  if (turn.role === "tool") return `Tool · ${turn.tool_name ?? profileLabel(session.harness_kind)}`;
  return `${turn.role[0]?.toUpperCase() ?? ""}${turn.role.slice(1)}`;
}

export function parseTurnHash(hash: string): number | null {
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
            "flex min-h-[64px] w-full flex-col justify-center gap-xs px-lg py-md text-left",
            props.active ? "bg-surface-float text-on-surface" : "spring-row hover:bg-code-well",
          ]}
          onClick={() => props.onSelect(props.item)}
        >
          <div class="flex items-baseline justify-between gap-sm">
            <span class={["truncate text-label-md text-on-surface", { "font-semibold": props.active }]}>
              {props.item.title ?? props.item.native_session_id}
            </span>
            <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
              {relativeSessionAge(props.item.last_activity_at ?? props.item.started_at) ?? `${String(props.item.turn_count)}t`}
            </span>
          </div>
          <div class="flex flex-wrap items-center justify-between gap-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
            <span>
              {props.item.member_name ?? "Member"} ·{" "}
              <span class={props.active ? "text-primary" : ""}>{profileLabel(props.item.harness_kind)}</span>
              {props.item.incarnation_seq !== undefined && props.item.incarnation_seq > 1 ? ` · inc ${String(props.item.incarnation_seq)}` : ""}
            </span>
            <span>{props.item.turn_count > 0 ? `${String(props.item.turn_count)} turns` : (props.item.git_branch ?? props.item.outcome ?? "archive")}</span>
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
  readonly cacheInvalidationEpoch?: number;
  readonly redactedRevisionIds?: ReadonlySet<string>;
  readonly onSelectSession: (sessionId: string, incarnation?: number, turnSeq?: number) => void;
  readonly onLoadMoreSessions?: () => void;
  readonly onLoadMoreTurnHits?: () => void;
  readonly onLoadOlderTurns?: () => void;
  readonly onLoadNewerTurns?: () => void;
  /** Top visible transcript turn after a user scroll (P2-09); a same-session refresh re-centers on it. */
  readonly onVisibleTurnChange?: (turnSeq: number | null) => void;
  readonly onLoadMoreNotes?: () => void;
  readonly onQuarantineTurn: (turn: ArchivedTurn) => void;
  readonly onPinNote: (note: MemoryNote, pinned: boolean) => Promise<boolean> | boolean | undefined;
  readonly onApproveRevision: (note: MemoryNote, revision: MemoryRevision) => Promise<boolean> | boolean | undefined;
  readonly onRejectRevision: (note: MemoryNote, revision: MemoryRevision) => Promise<boolean> | boolean | undefined;
  readonly onEditNote: (noteId: string, payload: EditNotePayload) => Promise<boolean> | boolean | undefined;
  readonly onSupersedeNote: (note: MemoryNote, byNoteId: string) => Promise<boolean> | boolean | undefined;
  readonly onLoadRevisions?: (noteId: string, cursor?: string | null) => Promise<LoadedRevisionsPage | null>;
}

function readSavedScroll(key: string): number {
  const raw = Number(readPreference(key));
  return Number.isFinite(raw) && raw > 0 ? raw : 0;
}

export function SessionsMemoryView(props: SessionsMemoryViewProps): JSX.Element {
  const [search, setSearch] = useSearchParams();
  const location = useLocation();
  const [moreOpen, setMoreOpen] = createSignal(false);
  const morePopover = createPopoverController();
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

  // P2-09: Measured variable-height virtualized session list with deferred scroll restoration.
  // Never persist clamped `0` during loading, and keep restoring across refreshes or paged loads
  // until the saved offset is reachable (never clearing an unreachable page-2+ offset while clamped on page 1).
  const listScrollKey = "scroll:sessions-list";
  const MAX_CATCHUP_PAGES = 5;
  let listEl: HTMLDivElement | undefined;
  let readerEl: HTMLDivElement | undefined;

  const sessionList = createVirtualList({
    keys: sessionKeys,
    estimateSize: () => 74,
  });

  let pendingListRestore: number | null = readSavedScroll(listScrollKey) || null;
  let listHasScrolledByUser = false;
  let restoringListNow = false;
  let listCatchUpPagesLoaded = 0;
  let lastListCatchUpCount = -1;

  createEffect(
    () => [props.loadingSessions, props.sessions.length, sessionList.totalSize(), props.hasMoreSessions === true] as const,
    ([loading, count, totalSize, hasMore]) => {
      const target = listEl;
      if (loading) {
        // Refresh / new search started: prepare to restore the latest persisted position once data returns.
        const saved = readSavedScroll(listScrollKey);
        if (saved > 0) {
          pendingListRestore = saved;
          listCatchUpPagesLoaded = 0;
          lastListCatchUpCount = -1;
        }
        return;
      }
      if (count === 0 || totalSize <= 0 || pendingListRestore === null || target === undefined) return;
      const desired = pendingListRestore;
      queueMicrotask(() => {
        if (props.loadingSessions || target !== listEl) return;
        restoringListNow = true;
        target.scrollTop = desired;
        const maxReachable = Math.max(0, target.scrollHeight - target.clientHeight);
        // Only clear pending restore once the scroll container actually has enough height to reach it!
        // If clamped on page 1 (e.g. saved offset belongs to page 2), keep pendingListRestore so
        // appending page 2 restores the exact position instead of overwriting it with a clamped value.
        if (maxReachable >= desired || target.scrollTop >= desired - 1) {
          pendingListRestore = null;
          listCatchUpPagesLoaded = 0;
          lastListCatchUpCount = -1;
        } else if (
          hasMore &&
          props.onLoadMoreSessions !== undefined &&
          listCatchUpPagesLoaded < MAX_CATCHUP_PAGES &&
          count !== lastListCatchUpCount
        ) {
          // P2-09: Bounded catch-up paging when remounting with a saved offset beyond page 1.
          listCatchUpPagesLoaded += 1;
          lastListCatchUpCount = count;
          props.onLoadMoreSessions();
        }
        requestAnimationFrame(() => {
          restoringListNow = false;
        });
      });
    },
  );

  onSettled(() => {
    return () => {
      if (!props.loadingSessions && listEl !== undefined && listEl.isConnected && pendingListRestore === null && (listHasScrolledByUser || listEl.scrollTop > 0)) {
        writePreference(listScrollKey, listEl.scrollTop > 0 ? String(Math.round(listEl.scrollTop)) : null);
      }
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

  const readerScrollKey = (): string | null => {
    const s = props.selectedSession;
    return s === null ? null : `scroll:archive:${s.session_id}:${String(s.incarnation_seq ?? 1)}`;
  };

  let restoredReaderKey: string | null = null;
  let restoringReaderNow = false;
  /** Last cited turn scrolled to per reader key, so a refresh of the same window does not snap back to it. */
  let citedAppliedKey: string | null = null;
  /** P2-09: Top visible turn and its offset from the reader top, the stable anchor a refresh restores. */
  let readerAnchor: { readonly key: string; readonly seq: number; readonly offset: number } | null = null;

  const trackReaderAnchor = (reader: HTMLElement, key: string): void => {
    const top = reader.getBoundingClientRect().top;
    const articles = Array.from(reader.querySelectorAll<HTMLElement>("article[id^='turn-']"));
    const anchorEl = articles.find((el) => el.getBoundingClientRect().top >= top) ?? articles.find((el) => el.getBoundingClientRect().bottom > top);
    const seq = anchorEl === undefined ? null : parseTurnHash(`#${anchorEl.id}`);
    readerAnchor = anchorEl === undefined || seq === null ? null : { key, seq, offset: anchorEl.getBoundingClientRect().top - top };
    props.onVisibleTurnChange?.(readerAnchor?.seq ?? null);
  };

  createEffect(
    () => {
      const cited = highlightTurn();
      const turns = visibleTurns();
      const citedMounted = cited !== null && turns.some((t) => t.turn_seq === cited);
      return [props.selectedSession?.session_id, props.selectedSession?.incarnation_seq, cited, citedMounted, turns.length, props.loadingTurns] as const;
    },
    ([sid, , cited, citedMounted, count, loading]) => {
      // P2-09: Clearing the citation rearms it, so Back/Forward to the same cited turn scrolls and focuses it again.
      if (cited === null) citedAppliedKey = null;
      if (loading) {
        // P2-09: Same-session refresh hides content while loading; restore again once fresh turns mount.
        restoredReaderKey = null;
        return;
      }
      const key = readerScrollKey();
      if (sid === undefined || key === null || count === 0) return;
      const citedKey = cited === null ? null : `${key}#${String(cited)}`;
      // A citation is consumed only once its window is mounted, never by the previous window still on screen.
      if (citedMounted && citedKey !== citedAppliedKey) {
        citedAppliedKey = citedKey;
        restoredReaderKey = key;
        readerAnchor = null;
        queueMicrotask(() => {
          const targetEl = document.getElementById(`turn-${String(cited)}`);
          if (targetEl !== null) {
            targetEl.scrollIntoView({ block: "center" });
            targetEl.focus({ preventScroll: true });
          }
        });
        return;
      }
      const target = readerEl;
      if (key === restoredReaderKey || target === undefined) return;
      const anchor = readerAnchor?.key === key ? readerAnchor : null;
      queueMicrotask(() => {
        if (props.loadingTurns || target !== readerEl || key !== readerScrollKey()) return;
        restoringReaderNow = true;
        if (anchor !== null) {
          // P2-09: Restore the exact turn anchor; a window that lacks it retries when more turns mount.
          const anchorEl = document.getElementById(`turn-${String(anchor.seq)}`);
          if (anchorEl !== null) {
            target.scrollTop += anchorEl.getBoundingClientRect().top - target.getBoundingClientRect().top - anchor.offset;
            restoredReaderKey = key;
          }
        } else {
          // A clamped offset (saved beyond the mounted turns) keeps retrying as later turns mount.
          const saved = readSavedScroll(key);
          if (saved > 0) target.scrollTop = saved;
          if (target.scrollTop >= saved - 1) restoredReaderKey = key;
        }
        requestAnimationFrame(() => {
          restoringReaderNow = false;
        });
      });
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
              class="h-8 w-full rounded-sm border border-hairline bg-canvas pl-8 pr-sm text-body-sm text-on-surface placeholder:text-ink-secondary focus:border-primary focus:outline-none"
              onInput={(e) => setSearch({ q: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
            />
          </div>
        </div>

        <div class="flex min-h-8 items-center justify-between gap-xs border-b border-hairline bg-code-well px-md">
          <div class="flex min-w-0 items-center gap-0.5">
            <Show when={(props.projects?.length ?? 0) > 0}>
              <SelectPopover
                ariaLabel="Filter by project"
                placeholder="Project"
                value={projectFilter()}
                options={(props.projects ?? []).map((p) => ({ value: p.id, label: p.name }))}
                onChange={(next) => setSearch({ project: next === "" ? undefined : next })}
                class="px-1 text-label-xs"
              />
            </Show>
            <Show when={(props.members?.length ?? 0) > 0}>
              <SelectPopover
                ariaLabel="Filter by member"
                placeholder="Member"
                value={authorFilter()}
                options={(props.members ?? []).map((m) => ({ value: m.id, label: m.display_name }))}
                onChange={(next) => setSearch({ author: next === "" ? undefined : next })}
                class="px-1 text-label-xs"
              />
            </Show>
            <SelectPopover
              ariaLabel="Filter by harness"
              placeholder="Harness"
              value={harness()}
              options={HARNESS_OPTIONS.map((h) => ({ value: h, label: profileLabel(h) }))}
              onChange={(next) => setSearch({ harness: next === "" ? undefined : next })}
              class="px-1 text-label-xs"
            />
            <Popover controller={morePopover} open={moreOpen()} onOpenChange={setMoreOpen}>
              <PopoverTrigger
                aria-label="More session filters"
                class={[
                  "inline-flex h-7 items-center gap-0.5 rounded-xs px-1 text-label-xs transition-colors duration-spring ease-spring hover:text-on-surface",
                  outcome() !== "" || branch() !== "" ? "font-medium text-primary" : "text-ink-secondary",
                ]}
              >
                <span>More</span>
                <Icon name="chevron" size={11} class="opacity-75" />
              </PopoverTrigger>
              <PopoverSurface align="start" class="w-60 p-md">
                <div class="flex flex-col gap-sm">
                  <div class="flex flex-col gap-xs">
                    <span class="text-label-xs uppercase text-ink-secondary">Outcome</span>
                    <div class="flex flex-wrap gap-xs">
                      <button
                        type="button"
                        class={[
                          "h-7 rounded-xs px-sm text-label-xs transition-colors duration-spring ease-spring",
                          outcome() === "" ? "bg-surface text-on-surface milled-bevel" : "text-ink-secondary hover:text-on-surface",
                        ]}
                        onClick={() => setSearch({ outcome: undefined })}
                      >
                        Any
                      </button>
                      <For each={OUTCOME_OPTIONS}>
                        {(o) => (
                          <button
                            type="button"
                            class={[
                              "h-7 rounded-xs px-sm text-label-xs transition-colors duration-spring ease-spring",
                              outcome() === o ? "bg-surface text-primary milled-bevel" : "text-ink-secondary hover:text-on-surface",
                            ]}
                            onClick={() => setSearch({ outcome: o })}
                          >
                            {o}
                          </button>
                        )}
                      </For>
                    </div>
                  </div>
                  <label class="flex flex-col gap-xs text-label-xs uppercase text-ink-secondary">
                    Branch
                    <input
                      type="text"
                      aria-label="Filter by branch"
                      placeholder="main"
                      value={branch()}
                      class="h-7 rounded-xs border border-hairline bg-canvas px-sm font-mono text-mono-xs text-on-surface placeholder:text-ink-secondary focus:border-primary focus:outline-none"
                      onInput={(e) => setSearch({ branch: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
                    />
                  </label>
                </div>
              </PopoverSurface>
            </Popover>
          </div>
          <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
            {String(props.sessions.length)} sessions{props.hasMoreSessions === true ? "+" : ""}
          </span>
        </div>

        {/* Safe Offset-Span FTS Turn Hits (when searching) */}
        <Show when={!props.loadingSessions && props.turnHits.length > 0}>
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
          onScroll={(e) => {
            if (props.loadingSessions || restoringListNow) return;
            const top = Math.round(e.currentTarget.scrollTop);
            // If we are still waiting to reach a deeper saved page-2+ offset, don't clobber it with a clamped scrollTop.
            if (pendingListRestore !== null && top < pendingListRestore) return;
            pendingListRestore = null;
            listHasScrolledByUser = true;
            writePreference(listScrollKey, top > 0 ? String(top) : null);
          }}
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
      <section aria-label="Memory and transcript reader" class="flex min-h-0 min-w-0 flex-col bg-transparent">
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
              if (props.loadingTurns || restoringReaderNow) return;
              const key = readerScrollKey();
              if (key === null) return;
              // A user scroll takes over from any pending restoration.
              restoredReaderKey = key;
              writePreference(key, e.currentTarget.scrollTop > 0 ? String(Math.round(e.currentTarget.scrollTop)) : null);
              trackReaderAnchor(e.currentTarget, key);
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
                          {sess().member_name ?? "Member"} · {profileLabel(sess().harness_kind)} · inc {String(sess().incarnation_seq ?? 1)} · {sess().git_branch ?? "detached"}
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

                    <Show when={!props.loadingTurns && props.hasOlderTurns === true && props.onLoadOlderTurns !== undefined}>
                      <div class="flex justify-center">
                        <button
                          type="button"
                          disabled={props.loadingTurns}
                          class="min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary"
                          onClick={() => props.onLoadOlderTurns?.()}
                        >
                          Load earlier turns
                        </button>
                      </div>
                    </Show>

                    <Show when={!props.loadingTurns} fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading transcript…</p>}>
                      <div class="flex flex-col divide-y divide-hairline overflow-hidden rounded bg-surface milled-bevel dual-shadow">
                        <For each={visibleTurns()} fallback={<p class="p-lg text-body-sm text-ink-secondary">No visible turns under the current lens.</p>}>
                          {(turn) => {
                            const highlighted = (): boolean => highlightTurn() === turn.turn_seq;
                            return (
                              <article
                                id={`turn-${String(turn.turn_seq)}`}
                                tabindex={highlighted() ? -1 : undefined}
                                data-highlighted={highlighted() ? "true" : "false"}
                                class={[
                                  "group flex flex-col gap-sm p-lg outline-none transition-colors duration-spring ease-spring focus:ring-2 focus:ring-inset focus:ring-primary",
                                  highlighted() ? "bg-surface-float ring-1 ring-inset ring-primary/60" : "",
                                ]}
                              >
                                <div class="flex items-baseline justify-between gap-sm">
                                  <div class="flex min-w-0 items-baseline gap-sm">
                                    <span class="text-label-sm font-semibold text-on-surface">{turnSpeakerLabel(turn, sess())}</span>
                                    <Show when={turn.tool_name}>
                                      {(tool) => <span class="font-mono text-mono-xs text-primary">{tool()}</span>}
                                    </Show>
                                    <Show when={turn.is_imported_seed}>
                                      <span class="font-mono text-mono-xs text-ink-muted">imported seed</span>
                                    </Show>
                                  </div>
                                  <div class="flex shrink-0 items-center gap-sm">
                                    <Show when={turn.occurred_at}>
                                      {(at) => (
                                        <time class="font-mono text-mono-xs tabular-nums text-ink-secondary" datetime={at()}>
                                          {turnTimeFormat.format(new Date(at()))}
                                        </time>
                                      )}
                                    </Show>
                                    <Show when={lens() === "trace"}>
                                      <span class="font-mono text-mono-xs tabular-nums text-ink-muted">#{String(turn.turn_seq)}</span>
                                    </Show>
                                    <Show when={!turn.is_quarantined}>
                                      <button
                                        type="button"
                                        class="h-6 rounded-xs px-xs font-mono text-mono-xs text-ink-secondary opacity-0 transition-opacity duration-spring ease-spring hover:bg-rose-tint hover:text-rose focus:opacity-100 group-hover:opacity-100 group-focus-within:opacity-100"
                                        onClick={() => props.onQuarantineTurn(turn)}
                                      >
                                        Quarantine
                                      </button>
                                    </Show>
                                  </div>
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

                    <Show when={!props.loadingTurns && props.hasNewerTurns === true && props.onLoadNewerTurns !== undefined}>
                      <div class="flex justify-center">
                        <button
                          type="button"
                          disabled={props.loadingTurns}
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
                {...(props.cacheInvalidationEpoch === undefined ? {} : { cacheInvalidationEpoch: props.cacheInvalidationEpoch })}
                {...(props.redactedRevisionIds === undefined ? {} : { redactedRevisionIds: props.redactedRevisionIds })}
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
