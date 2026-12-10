import type { JSX } from "@solidjs/web";
import { useNavigate, useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import { createTask, fetchBoard, formatApiError, updateTaskState } from "../lib/portal-api.ts";
import type { BoardResponse, BoardTask, TaskState } from "../lib/portal-schemas.ts";
import { Dialog, DialogClose, DialogSurface, DialogTrigger, createDialogController } from "../primitives/dialog.tsx";
import { Segmented } from "../primitives/tabs.tsx";

const VIEW_MODES = [
  { value: "list", label: "List" },
  { value: "board", label: "Board" },
] as const;
type ViewMode = (typeof VIEW_MODES)[number]["value"];

const COLUMNS: readonly { readonly state: TaskState; readonly label: string }[] = [
  { state: "open", label: "Open" },
  { state: "in_progress", label: "In Progress" },
  { state: "in_review", label: "In Review" },
  { state: "blocked", label: "Blocked" },
  { state: "done", label: "Done" },
];

const MODE_BADGE: Record<BoardTask["execution_mode"], { readonly label: string; readonly cls: string }> = {
  co_working: { label: "Co-working", cls: "text-primary" },
  gdd_auto: { label: "GDD Auto", cls: "text-amber-ink" },
  pr_review_auto: { label: "PR Review", cls: "text-amber-ink" },
};

function NewTaskDialog(props: {
  readonly projects: BoardResponse["projects"];
  readonly onCreated: (workroomId: string) => void;
}): JSX.Element {
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [title, setTitle] = createSignal("");
  const [projectId, setProjectId] = createSignal("");
  const [profile, setProfile] = createSignal("codex");
  const [contract, setContract] = createSignal("");
  const [error, setError] = createSignal<string | null>(null);
  const [busy, setBusy] = createSignal(false);

  const submit = async (event: SubmitEvent): Promise<void> => {
    event.preventDefault();
    const trimmed = title().trim();
    if (trimmed === "") {
      setError("Title is required.");
      return;
    }
    setBusy(true);
    setError(null);
    const chosenProject = projectId() || props.projects[0]?.id;
    const res = await createTask({
      title: trimmed,
      ...(chosenProject === undefined ? {} : { project_id: chosenProject }),
      default_agent_profile: profile(),
      ...(contract().trim() === "" ? {} : { contract: contract().trim() }),
    });
    setBusy(false);
    if (res.ok) {
      setTitle("");
      setContract("");
      setOpen(false);
      props.onCreated(res.data.workroom_id);
    } else {
      // P2-07: Retain draft inputs on failure and surface explicit rejection details.
      setError(formatApiError(res.error, "Could not create task"));
    }
  };

  return (
    <Dialog controller={controller} open={open()} onOpenChange={setOpen}>
      <DialogTrigger class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen">
        New Task
      </DialogTrigger>
      <DialogSurface title="Create Task & Workroom" description="Creates a durable task, contract revision, and live Workroom.">
        <form class="flex flex-col gap-md" onSubmit={(e) => void submit(e)}>
          <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
            Title
            <input
              type="text"
              required
              value={title()}
              placeholder="Enforce host filesystem worktree writer lock"
              class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
              onInput={(e) => setTitle(e.currentTarget.value)}
            />
          </label>
          <div class="grid grid-cols-2 gap-sm">
            <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
              Project
              <select
                value={projectId() || props.projects[0]?.id || ""}
                class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
                onChange={(e) => setProjectId(e.currentTarget.value)}
              >
                <For each={props.projects}>{(p) => <option value={p.id}>{p.name}</option>}</For>
              </select>
            </label>
            <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
              Default harness
              <select
                value={profile()}
                class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
                onChange={(e) => setProfile(e.currentTarget.value)}
              >
                <option value="codex">Codex</option>
                <option value="claude_code">Claude Code</option>
                <option value="omp">OMP</option>
                <option value="pi">Pi</option>
              </select>
            </label>
          </div>
          <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
            Task contract (optional)
            <textarea
              rows="3"
              value={contract()}
              placeholder="Acceptance criteria, target files, and non-goals…"
              class="rounded-sm border border-hairline bg-canvas p-sm text-body-sm text-on-surface"
              onInput={(e) => setContract(e.currentTarget.value)}
            />
          </label>
          <Show when={error()}>{(msg) => <p role="alert" class="text-label-sm text-rose">{msg()}</p>}</Show>
          <div class="flex justify-end gap-sm pt-xs">
            <DialogClose class="inline-flex min-h-9 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel">
              Cancel
            </DialogClose>
            <button
              type="submit"
              disabled={busy()}
              class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-60"
            >
              {busy() ? "Creating…" : "Create & Open Workroom"}
            </button>
          </div>
        </form>
      </DialogSurface>
    </Dialog>
  );
}

export interface BoardViewProps {
  readonly data: BoardResponse | null;
  readonly loading: boolean;
  readonly error: string | null;
  readonly mutationError?: string | null;
  readonly hasMore?: boolean;
  readonly title?: string;
  readonly onStateChange?: (task: BoardTask, next: TaskState) => void;
  readonly onCreated?: (workroomId: string) => void;
  readonly onLoadMore?: () => void;
}

export function BoardView(props: BoardViewProps): JSX.Element {
  const [search, setSearch] = useSearchParams();
  const viewMode = (): ViewMode => (search["view"] === "board" ? "board" : "list");
  const projectFilter = (): string => (typeof search["project"] === "string" ? search["project"] : "");
  const stateFilter = (): string => (typeof search["state"] === "string" ? search["state"] : "");
  const modeFilter = (): string => (typeof search["mode"] === "string" ? search["mode"] : "");
  const queryFilter = (): string => (typeof search["q"] === "string" ? search["q"] : "");

  // P2-09: Defer scroll restoration until async board data has loaded & mounted its scroll range.
  // Never persist clamped `0` during loading, and keep restoring across refreshes or paged loads
  // until the saved offset is reachable!
  const boardScrollKey = "scroll:route:board";
  const MAX_CATCHUP_PAGES = 5;
  let scrollEl: HTMLDivElement | undefined;
  const readSavedBoardScroll = (): number => {
    const raw = Number(readPreference(boardScrollKey));
    return Number.isFinite(raw) && raw > 0 ? raw : 0;
  };
  let pendingScrollRestore: number | null = readSavedBoardScroll() || null;
  let userScrolled = false;
  let restoringNow = false;
  let catchUpPagesLoaded = 0;
  let lastCatchUpCount = -1;

  createEffect(
    () => [props.loading, props.data?.tasks.length ?? 0, props.hasMore === true] as const,
    ([loading, count, hasMore]) => {
      const target = scrollEl;
      if (loading) {
        const saved = readSavedBoardScroll();
        if (saved > 0) {
          pendingScrollRestore = saved;
          catchUpPagesLoaded = 0;
          lastCatchUpCount = -1;
        }
        return;
      }
      if (count === 0 || pendingScrollRestore === null || target === undefined) return;
      const desired = pendingScrollRestore;
      queueMicrotask(() => {
        if (props.loading || target !== scrollEl) return;
        restoringNow = true;
        target.scrollTop = desired;
        const maxReachable = Math.max(0, target.scrollHeight - target.clientHeight);
        if (maxReachable >= desired || target.scrollTop >= desired - 1) {
          pendingScrollRestore = null;
          catchUpPagesLoaded = 0;
          lastCatchUpCount = -1;
        } else if (hasMore && props.onLoadMore !== undefined && catchUpPagesLoaded < MAX_CATCHUP_PAGES && count !== lastCatchUpCount) {
          catchUpPagesLoaded += 1;
          lastCatchUpCount = count;
          props.onLoadMore();
        }
        requestAnimationFrame(() => {
          restoringNow = false;
        });
      });
    },
  );
  onSettled(() => {
    return () => {
      if (!props.loading && scrollEl !== undefined && scrollEl.isConnected && pendingScrollRestore === null && (userScrolled || scrollEl.scrollTop > 0)) {
        writePreference(boardScrollKey, scrollEl.scrollTop > 0 ? String(Math.round(scrollEl.scrollTop)) : null);
      }
    };
  });

  const tasks = createMemo(() => {
    const all = props.data?.tasks ?? [];
    const proj = projectFilter();
    const st = stateFilter();
    const md = modeFilter();
    const q = queryFilter().trim().toLowerCase();
    return all.filter((t) => {
      if (proj !== "" && t.project_id !== proj) return false;
      if (st !== "" && t.state !== st) return false;
      if (md !== "" && t.execution_mode !== md) return false;
      if (q !== "" && !t.title.toLowerCase().includes(q) && !t.reference.toLowerCase().includes(q)) return false;
      return true;
    });
  });

  return (
    <main class="flex min-h-0 min-w-0 flex-1 flex-col bg-canvas">
      <header class="frosted-md flex min-h-[52px] items-center justify-between gap-lg border-b border-hairline bg-surface/80 px-xl">
        <div class="flex items-center gap-sm">
          <span class="font-mono text-mono-sm text-ink-secondary">symmetry</span>
          <span class="text-ink-muted" aria-hidden="true">/</span>
          <h1 class="text-title-md text-on-surface">{props.title ?? "Projects & Tasks"}</h1>
          <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
            {String(tasks().length)} {tasks().length === 1 ? "task" : "tasks"}
            {props.hasMore === true ? "+" : ""}
          </span>
        </div>
        <div class="flex items-center gap-sm">
          <Segmented
            label="Task layout"
            items={VIEW_MODES}
            value={viewMode()}
            onChange={(next) => setSearch({ view: next === "list" ? undefined : next })}
          />
          <Show when={props.onCreated}>
            {(onCreated) => <NewTaskDialog projects={props.data?.projects ?? []} onCreated={onCreated()} />}
          </Show>
        </div>
      </header>

      <div class="flex flex-wrap items-center gap-sm border-b border-hairline bg-code-well px-xl py-sm">
        <input
          type="search"
          aria-label="Filter tasks"
          placeholder="Filter by title or reference…"
          value={queryFilter()}
          class="min-h-9 w-64 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface placeholder:text-ink-secondary"
          onInput={(e) => setSearch({ q: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
        />
        <select
          aria-label="Filter by project"
          value={projectFilter()}
          class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-label-sm text-on-surface"
          onChange={(e) => setSearch({ project: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
        >
          <option value="">All projects</option>
          <For each={props.data?.projects ?? []}>{(p) => <option value={p.id}>{p.name}</option>}</For>
        </select>
        <select
          aria-label="Filter by state"
          value={stateFilter()}
          class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-label-sm text-on-surface"
          onChange={(e) => setSearch({ state: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
        >
          <option value="">All states</option>
          <For each={COLUMNS}>{(c) => <option value={c.state}>{c.label}</option>}</For>
        </select>
        <select
          aria-label="Filter by execution mode"
          value={modeFilter()}
          class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-label-sm text-on-surface"
          onChange={(e) => setSearch({ mode: e.currentTarget.value === "" ? undefined : e.currentTarget.value })}
        >
          <option value="">All modes</option>
          <option value="co_working">Co-working</option>
          <option value="gdd_auto">GDD Auto</option>
          <option value="pr_review_auto">PR Review Auto</option>
        </select>
      </div>

      <div
        ref={scrollEl}
        class="min-h-0 flex-1 overflow-y-auto px-xl py-xl"
        onScroll={(e) => {
          if (props.loading || restoringNow) return;
          const top = Math.round(e.currentTarget.scrollTop);
          if (pendingScrollRestore !== null && top < pendingScrollRestore) return;
          pendingScrollRestore = null;
          userScrolled = true;
          writePreference(boardScrollKey, top > 0 ? String(top) : null);
        }}
      >
        <Show when={props.error}>
          {(msg) => <p role="alert" class="mb-md rounded bg-rose-tint p-md text-body-sm text-rose milled-bevel">{msg()}</p>}
        </Show>
        <Show when={props.mutationError}>
          {(msg) => <p role="alert" class="mb-md rounded bg-rose-tint p-md text-body-sm text-rose milled-bevel">{msg()}</p>}
        </Show>

        <Show when={!props.loading} fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading team tasks…</p>}>
          <Show
            when={viewMode() === "board"}
            fallback={
              <div class="mx-auto flex max-w-[1040px] flex-col gap-md">
                <div class="overflow-hidden rounded bg-surface milled-bevel dual-shadow">
                  <Show
                    when={tasks().length > 0}
                    fallback={<p class="p-xl text-center text-body-sm text-ink-secondary">No tasks match the current filters.</p>}
                  >
                    <table class="w-full border-collapse text-left">
                      <thead>
                        <tr class="border-b border-hairline bg-code-well text-label-xs uppercase text-ink-secondary">
                          <th class="px-lg py-sm font-medium">Task</th>
                          <th class="px-lg py-sm font-medium">State</th>
                          <th class="px-lg py-sm font-medium">Mode</th>
                          <th class="px-lg py-sm font-medium">Driver</th>
                          <th class="px-lg py-sm text-right font-medium">Workroom</th>
                        </tr>
                      </thead>
                      <tbody class="divide-y divide-hairline text-body-sm">
                        <For each={tasks()}>
                          {(task) => (
                            <tr class="transition-colors duration-spring ease-spring hover:bg-code-well">
                              <td class="px-lg py-md">
                                <div class="flex items-baseline gap-sm">
                                  <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">{task.reference}</span>
                                  <a
                                    href={task.workroom_id ? `/portal/workrooms/${encodeURIComponent(task.workroom_id)}` : "/portal/workrooms"}
                                    class="font-medium text-on-surface hover:text-primary"
                                  >
                                    {task.title}
                                  </a>
                                </div>
                              </td>
                              <td class="px-lg py-md">
                                <select
                                  aria-label={`State for ${task.reference}`}
                                  value={task.state}
                                  class="min-h-8 rounded-xs border border-hairline bg-canvas px-xs font-mono text-mono-xs text-on-surface"
                                  onChange={(e) => props.onStateChange?.(task, e.currentTarget.value as TaskState)}
                                >
                                  <For each={COLUMNS}>{(col) => <option value={col.state}>{col.label}</option>}</For>
                                </select>
                              </td>
                              <td class={["px-lg py-md font-mono text-mono-xs", MODE_BADGE[task.execution_mode].cls]}>
                                {MODE_BADGE[task.execution_mode].label}
                              </td>
                              <td class="px-lg py-md text-label-sm text-ink-secondary">{task.driver_name ?? "Unassigned"}</td>
                              <td class="px-lg py-md text-right font-mono text-mono-xs tabular-nums">
                                <Show when={task.workroom_id} fallback={<span class="text-ink-muted">—</span>}>
                                  {(rid) => (
                                    <a href={`/portal/workrooms/${encodeURIComponent(rid())}`} class="text-primary hover:underline">
                                      Open · #{String(task.room_seq)} →
                                    </a>
                                  )}
                                </Show>
                              </td>
                            </tr>
                          )}
                        </For>
                      </tbody>
                    </table>
                  </Show>
                </div>
                <Show when={props.hasMore === true && props.onLoadMore !== undefined}>
                  <div class="flex justify-center">
                    <button
                      type="button"
                      class="min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary"
                      onClick={() => props.onLoadMore?.()}
                    >
                      Load more tasks
                    </button>
                  </div>
                </Show>
              </div>
            }
          >
            <div class="grid grid-cols-1 gap-md md:grid-cols-3 xl:grid-cols-5">
              <For each={COLUMNS}>
                {(column) => {
                  const colTasks = createMemo(() => tasks().filter((t) => t.state === column.state));
                  return (
                    <section aria-label={column.label} class="flex flex-col gap-sm rounded bg-surface/70 p-sm milled-bevel">
                      <header class="flex items-baseline justify-between px-xs py-xs">
                        <h2 class="text-label-sm font-semibold text-on-surface">{column.label}</h2>
                        <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">{String(colTasks().length)}</span>
                      </header>
                      <div class="flex flex-col gap-sm">
                        <For
                          each={colTasks()}
                          fallback={<p class="px-xs py-md text-center font-mono text-mono-xs text-ink-secondary">Empty</p>}
                        >
                          {(task) => (
                            <article class="flex flex-col gap-xs rounded-sm bg-surface-float p-md milled-bevel">
                              <div class="flex items-baseline justify-between gap-xs font-mono text-mono-xs tabular-nums">
                                <span class="text-ink-secondary">{task.reference}</span>
                                <span class={MODE_BADGE[task.execution_mode].cls}>{MODE_BADGE[task.execution_mode].label}</span>
                              </div>
                              <a
                                href={task.workroom_id ? `/portal/workrooms/${encodeURIComponent(task.workroom_id)}` : "/portal/workrooms"}
                                class="text-label-md font-medium text-on-surface hover:text-primary"
                              >
                                {task.title}
                              </a>
                              <div class="flex items-center justify-between pt-xs font-mono text-mono-xs text-ink-secondary">
                                <span>{task.driver_name ?? "No driver"}</span>
                                <span>{task.default_agent_profile}</span>
                              </div>
                            </article>
                          )}
                        </For>
                      </div>
                    </section>
                  );
                }}
              </For>
            </div>
          </Show>
        </Show>
      </div>
    </main>
  );
}

export default function BoardPage(props: { readonly title?: string }): JSX.Element {
  const navigate = useNavigate();
  const [search] = useSearchParams();
  const [data, setData] = createSignal<BoardResponse | null>(null);
  /** Filter key that produced the currently installed `data` (P2-07). */
  const [dataFilterKey, setDataFilterKey] = createSignal<string | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const [mutationError, setMutationError] = createSignal<string | null>(null);
  const [loadingMore, setLoadingMore] = createSignal(false);

  // P2-07: Unified fetch fencing (shared filterKey + monotonic generation + AbortController)
  // covering initial load, filter change, append, AND mutation-rejection reconciliation,
  // plus last confirmed server state per task so failed readback NEVER leaves a rejected optimistic state!
  let activeController: AbortController | null = null;
  let loadGen = 0;
  let activeFilterKey = "";
  let lastConfirmedTasks = new Map<string, BoardTask>();
  const confirmedVersions = new Map<string, number>();
  /** Monotonic clock stamping each read start and each applied move ACK (P2-07 membership). */
  let clock = 0;
  const ackedAt = new Map<string, number>();

  const currentBoardFilters = () => {
    const project = typeof search["project"] === "string" ? search["project"] : undefined;
    const state = typeof search["state"] === "string" ? search["state"] : undefined;
    const mode = typeof search["mode"] === "string" ? search["mode"] : undefined;
    const q = typeof search["q"] === "string" ? search["q"] : undefined;
    return {
      ...(project === undefined ? {} : { project_id: project }),
      ...(state === undefined ? {} : { state }),
      ...(mode === undefined ? {} : { mode }),
      ...(q === undefined ? {} : { q }),
    };
  };

  const currentFilterKey = (): string => JSON.stringify(currentBoardFilters());

  /**
   * `keepAckedAfter`: a full-page read started at this clock tick. A stale page captured before a later
   * move ACK can omit that task entirely (Control re-sorts a moved task by `updated_at`), so every task
   * acknowledged after the read started is kept at the front, as an authoritative read would order it.
   */
  const reconcileTasksWithConfirmed = (
    incoming: readonly BoardTask[],
    preserveNewerConfirmed: boolean,
    keepAckedAfter: number | null,
  ): BoardTask[] => {
    if (!preserveNewerConfirmed) {
      lastConfirmedTasks = new Map();
      for (const t of incoming) {
        const ver = t.lock_version ?? 0;
        const known = confirmedVersions.get(t.id) ?? 0;
        if (ver > known) confirmedVersions.set(t.id, ver);
        lastConfirmedTasks.set(t.id, t);
      }
      return [...incoming];
    }
    const merged = incoming.map((t) => {
      const incomingVer = t.lock_version ?? 0;
      const ackVer = confirmedVersions.get(t.id) ?? 0;
      const ackTask = lastConfirmedTasks.get(t.id);
      if (ackTask !== undefined && ackVer > incomingVer) {
        return ackTask;
      }
      if (incomingVer >= ackVer) {
        confirmedVersions.set(t.id, incomingVer);
        lastConfirmedTasks.set(t.id, t);
      }
      return t;
    });
    if (keepAckedAfter === null) return merged;
    const present = new Set(incoming.map((t) => t.id));
    const acked = [...lastConfirmedTasks.values()].filter((t) => !present.has(t.id) && (ackedAt.get(t.id) ?? 0) > keepAckedAfter);
    return acked.length === 0 ? merged : [...acked, ...merged];
  };

  const load = (options: { readonly appendCursor?: string | null; readonly silent?: boolean } = {}): void => {
    const appendCursor = options.appendCursor ?? null;
    const filters = currentBoardFilters();
    const filterKey = JSON.stringify(filters);
    if (appendCursor !== null && (filterKey !== activeFilterKey || filterKey !== dataFilterKey() || loadingMore())) return;

    activeController?.abort();
    const controller = new AbortController();
    activeController = controller;
    const gen = ++loadGen;
    const startedAt = ++clock;
    activeFilterKey = filterKey;
    if (appendCursor === null && options.silent !== true) setLoading(true);
    if (appendCursor !== null) setLoadingMore(true);
    if (options.silent !== true) setError(null);

    void fetchBoard(
      {
        ...filters,
        ...(appendCursor === null ? {} : { cursor: appendCursor }),
      },
      controller.signal,
    ).then((res) => {
      if (controller.signal.aborted || gen !== loadGen || filterKey !== activeFilterKey) return;
      setLoading(false);
      setLoadingMore(false);
      if (res.ok) {
        if (appendCursor !== null) {
          const mergedPage = reconcileTasksWithConfirmed(res.data.tasks, true, null);
          setDataFilterKey(filterKey);
          setData((prev) => {
            if (prev === null) return { ...res.data, tasks: mergedPage };
            // A task moved meanwhile re-sorts by `updated_at` and can reappear on a later page: its
            // higher-version reconciled row replaces the visible one in place; only new IDs append.
            const page = new Map(mergedPage.map((t) => [t.id, t]));
            const tasks = prev.tasks.map((t) => {
              const next = page.get(t.id);
              if (next === undefined) return t;
              page.delete(t.id);
              return (next.lock_version ?? 0) > (t.lock_version ?? 0) ? next : t;
            });
            return { ...res.data, tasks: [...tasks, ...page.values()] };
          });
        } else {
          // P2-07: On silent reconciliation reads (or any same-filter refresh), NEVER let a
          // stale GET overwrite a task whose locally acknowledged lock_version is strictly newer!
          const preserveNewer = options.silent === true || dataFilterKey() === filterKey;
          const mergedTasks = reconcileTasksWithConfirmed(res.data.tasks, preserveNewer, startedAt);
          setDataFilterKey(filterKey);
          setData({ ...res.data, tasks: mergedTasks });
        }
      } else {
        setError(formatApiError(res.error, "Failed to load board"));
      }
    });
  };

  createEffect(
    () => [search["project"], search["state"], search["mode"], search["q"]] as const,
    () => {
      load();
      return () => {
        activeController?.abort();
      };
    },
  );

  // P2-07: Fence each pending task mutation with its own monotonic mutation ID so overlapping
  // writes cannot overwrite or roll back to a never-committed intermediate state; reconcile from
  // authoritative server readback on error (strictly fenced to the active filter key)!
  let nextMutationId = 0;
  const latestMutationByTask = new Map<string, number>();

  const changeState = (task: BoardTask, next: TaskState): void => {
    setMutationError(null);
    const mutationId = ++nextMutationId;
    latestMutationByTask.set(task.id, mutationId);
    const filterKeyAtStart = activeFilterKey;
    const confirmedSnapshot = lastConfirmedTasks.get(task.id) ?? task;
    const expectedVersion = confirmedSnapshot.lock_version ?? task.lock_version ?? 1;
    setData((prev) =>
      prev === null
        ? null
        : {
            ...prev,
            tasks: prev.tasks.map((t) => (t.id === task.id ? { ...t, state: next } : t)),
          },
    );
    void updateTaskState(task.id, next, expectedVersion).then((res) => {
      const isLatest = latestMutationByTask.get(task.id) === mutationId;
      if (isLatest) latestMutationByTask.delete(task.id);
      if (res.ok) {
        const nextVersion = typeof res.data["lock_version"] === "number" ? res.data["lock_version"] : expectedVersion + 1;
        const committedState = typeof res.data["state"] === "string" ? (res.data["state"] as TaskState) : next;
        // P2-07: A readback already installed a newer committed version; this older ACK's state
        // must not be stamped onto it (that state/version pair was never committed by Control).
        if (nextVersion < (confirmedVersions.get(task.id) ?? 0)) return;
        confirmedVersions.set(task.id, nextVersion);
        ackedAt.set(task.id, ++clock);
        lastConfirmedTasks.set(task.id, {
          ...(lastConfirmedTasks.get(task.id) ?? confirmedSnapshot),
          lock_version: nextVersion,
          state: committedState,
        });
        setData((prev) =>
          prev === null
            ? null
            : {
                ...prev,
                tasks: prev.tasks.map((t) =>
                  t.id === task.id ? { ...t, lock_version: nextVersion, ...(isLatest ? { state: committedState } : {}) } : t,
                ),
              },
        );
      } else {
        setMutationError(formatApiError(res.error, `Could not move ${task.reference} to ${next}`));
        // P2-07: Immediately revert the rejected optimistic state to the last confirmed server
        // state (so even if readback fails, the rejected optimistic state NEVER remains visible!).
        if (isLatest) {
          const fallback = lastConfirmedTasks.get(task.id) ?? confirmedSnapshot;
          setData((prev) =>
            prev === null
              ? null
              : {
                  ...prev,
                  tasks: prev.tasks.map((t) => (t.id === task.id ? fallback : t)),
                },
          );
          // Only trigger fenced authoritative reconciliation if the user is still on the same filter view!
          if (activeFilterKey === filterKeyAtStart) {
            load({ silent: true });
          }
        }
      }
    });
  };

  return (
    <BoardView
      data={data()}
      loading={loading()}
      error={error()}
      mutationError={mutationError()}
      hasMore={data()?.has_more === true && dataFilterKey() === currentFilterKey() && !loadingMore()}
      {...(props.title === undefined ? {} : { title: props.title })}
      onStateChange={changeState}
      onLoadMore={() => {
        if (dataFilterKey() !== currentFilterKey()) return;
        const cursor = data()?.next_cursor ?? null;
        if (cursor === null) return;
        load({ appendCursor: cursor });
      }}
      onCreated={(workroomId) => navigate(`/portal/workrooms/${encodeURIComponent(workroomId)}`)}
    />
  );
}
