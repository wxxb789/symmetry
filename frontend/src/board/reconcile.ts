/**
 * Confirmed-version reconciliation for the Pull Board (P2-07). Pure: every function returns a new
 * `Board`. A read can be older than a move Control already acknowledged, so the board remembers the
 * newest confirmed row per task (by `lock_version`) and never lets an older row replace it, and a
 * rejected optimistic state never stays visible even if the readback fails.
 */
import type { BoardResponse, BoardTask, TaskState, TaskStateReceipt } from "../lib/contract.ts";

export interface Board {
  /** The visible page. */
  readonly page: BoardResponse | null;
  /** Filter key that produced `page`. */
  readonly filterKey: string | null;
  /** Orders read starts, move starts and applied move ACKs. */
  readonly clock: number;
  /** Last server-confirmed row per task. */
  readonly confirmed: ReadonlyMap<string, BoardTask>;
  /** Highest `lock_version` seen per task; never decreases. */
  readonly versions: ReadonlyMap<string, number>;
  /** Clock tick of each task's latest applied move ACK. */
  readonly ackedAt: ReadonlyMap<string, number>;
  /** Latest unanswered move per task. */
  readonly pending: ReadonlyMap<string, number>;
}

export const emptyBoard: Board = {
  page: null,
  filterKey: null,
  clock: 0,
  confirmed: new Map(),
  versions: new Map(),
  ackedAt: new Map(),
  pending: new Map(),
};

export interface Move {
  readonly id: number;
  readonly next: TaskState;
  /** The fence sent with the move. */
  readonly expectedVersion: number;
  /** The row to fall back to if nothing newer is ever confirmed. */
  readonly snapshot: BoardTask;
}

const version = (task: BoardTask): number => task.lock_version;

/** The filters Control applied to a read, as its filter key carries them. */
interface Filters {
  readonly project_id?: string;
  readonly state?: string;
  readonly mode?: string;
  readonly q?: string;
}

/** Mirrors Control's board query: empty values do not filter, `q` is a trimmed case-insensitive substring. */
function matchesFilter(task: BoardTask, filterKey: string): boolean {
  const { project_id, state, mode, q } = JSON.parse(filterKey) as Filters;
  const needle = q?.trim().toLowerCase() ?? "";
  return (
    (!project_id || task.project_id === project_id) &&
    (!state || task.state === state) &&
    (!mode || task.execution_mode === mode) &&
    (needle === "" || task.title.toLowerCase().includes(needle) || task.reference.toLowerCase().includes(needle))
  );
}

function mapTasks(page: BoardResponse | null, map: (task: BoardTask) => BoardTask): BoardResponse | null {
  return page === null ? null : { ...page, tasks: page.tasks.map(map) };
}

/** Ticks the clock; `startedAt` is handed back to `replacePage` with that read's response. */
export function startRead(board: Board): { readonly board: Board; readonly startedAt: number } {
  const startedAt = board.clock + 1;
  return { board: { ...board, clock: startedAt }, startedAt };
}

/** Substitutes newer confirmed rows for stale incoming ones and records the rest. */
function mergeConfirmed(board: Board, incoming: readonly BoardTask[]) {
  const confirmed = new Map(board.confirmed);
  const versions = new Map(board.versions);
  const tasks = incoming.map((task) => {
    const known = versions.get(task.id) ?? 0;
    const row = confirmed.get(task.id);
    if (row !== undefined && known > version(task)) return row;
    if (version(task) >= known) {
      versions.set(task.id, version(task));
      confirmed.set(task.id, task);
    }
    return task;
  });
  return { confirmed, versions, tasks };
}

/**
 * Installs a first-page read. A read for another filter replaces the confirmed rows outright, unless
 * it is a `silent` reconciliation read. A same-filter (or silent) read keeps newer confirmed rows.
 */
export function replacePage(
  board: Board,
  response: BoardResponse,
  read: { readonly filterKey: string; readonly startedAt: number; readonly silent: boolean },
): Board {
  const install = { ...board, filterKey: read.filterKey };
  if (!read.silent && board.filterKey !== read.filterKey) {
    const versions = new Map(board.versions);
    for (const task of response.tasks) {
      if (version(task) > (versions.get(task.id) ?? 0)) versions.set(task.id, version(task));
    }
    return { ...install, confirmed: new Map(response.tasks.map((t) => [t.id, t])), versions, page: response };
  }
  const { confirmed, versions, tasks } = mergeConfirmed(board, response.tasks);
  // A stale page captured before a later move ACK can omit that task entirely (Control re-sorts a
  // moved task by `updated_at`), so every task acknowledged after the read started is kept at the
  // front, as an authoritative read would order it. A move can also take a task out of the filter;
  // then the omission is correct and the row is not re-added.
  const present = new Set(response.tasks.map((t) => t.id));
  const acked = [...confirmed.values()].filter(
    (t) => !present.has(t.id) && (board.ackedAt.get(t.id) ?? 0) > read.startedAt && matchesFilter(t, read.filterKey),
  );
  return { ...install, confirmed, versions, page: { ...response, tasks: [...acked, ...tasks] } };
}

/**
 * Appends a later page. A task moved meanwhile re-sorts by `updated_at` and can reappear: its
 * higher-version reconciled row replaces the visible one in place, and only new IDs append.
 */
export function appendPage(board: Board, response: BoardResponse, filterKey: string): Board {
  const { confirmed, versions, tasks } = mergeConfirmed(board, response.tasks);
  const install = { ...board, filterKey, confirmed, versions };
  if (board.page === null) return { ...install, page: { ...response, tasks } };
  const added = new Map(tasks.map((t) => [t.id, t]));
  const kept = board.page.tasks.map((task) => {
    const next = added.get(task.id);
    if (next === undefined) return task;
    added.delete(task.id);
    return version(next) > version(task) ? next : task;
  });
  return { ...install, page: { ...response, tasks: [...kept, ...added.values()] } };
}

/** Shows the move optimistically and fences it with the last confirmed `lock_version`. */
export function startMove(board: Board, task: BoardTask, next: TaskState): { readonly board: Board; readonly move: Move } {
  const id = board.clock + 1;
  const snapshot = board.confirmed.get(task.id) ?? task;
  return {
    board: {
      ...board,
      clock: id,
      pending: new Map(board.pending).set(task.id, id),
      page: mapTasks(board.page, (t) => (t.id === task.id ? { ...t, state: next } : t)),
    },
    move: { id, next, expectedVersion: snapshot.lock_version, snapshot },
  };
}

function settleMove(board: Board, move: Move): { readonly board: Board; readonly isLatest: boolean } {
  if (board.pending.get(move.snapshot.id) !== move.id) return { board, isLatest: false };
  const pending = new Map(board.pending);
  pending.delete(move.snapshot.id);
  return { board: { ...board, pending }, isLatest: true };
}

/**
 * Applies an accepted move. Only the latest move of a task sets the visible state. An ACK older than
 * an already confirmed version is dropped: that state/version pair was never committed by Control.
 */
export function acceptMove(board: Board, move: Move, receipt: TaskStateReceipt): Board {
  const settled = settleMove(board, move);
  const current = settled.board;
  const taskId = move.snapshot.id;
  const { lock_version: lockVersion, state } = receipt;
  if (lockVersion < (current.versions.get(taskId) ?? 0)) return current;
  const tick = current.clock + 1;
  return {
    ...current,
    clock: tick,
    versions: new Map(current.versions).set(taskId, lockVersion),
    ackedAt: new Map(current.ackedAt).set(taskId, tick),
    confirmed: new Map(current.confirmed).set(taskId, {
      ...(current.confirmed.get(taskId) ?? move.snapshot),
      lock_version: lockVersion,
      state,
    }),
    page: mapTasks(current.page, (t) =>
      t.id === taskId ? { ...t, lock_version: lockVersion, ...(settled.isLatest ? { state } : {}) } : t,
    ),
  };
}

/**
 * Reverts a rejected move to the last confirmed row, unless a later move of the task is pending.
 * `reverted` tells the caller to reconcile with an authoritative read.
 */
export function rejectMove(board: Board, move: Move): { readonly board: Board; readonly reverted: boolean } {
  const settled = settleMove(board, move);
  if (!settled.isLatest) return { board: settled.board, reverted: false };
  const taskId = move.snapshot.id;
  const fallback = settled.board.confirmed.get(taskId) ?? move.snapshot;
  return {
    board: { ...settled.board, page: mapTasks(settled.board.page, (t) => (t.id === taskId ? fallback : t)) },
    reverted: true,
  };
}
