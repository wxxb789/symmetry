import fc from "fast-check";
import { describe, expect, it } from "vitest";
import type { BoardTask, TaskState } from "../lib/contract.ts";
import { board as boardView, boardTask } from "../test-support/portal.ts";
import { uuid } from "../test-support/wire.ts";
import { acceptMove, appendPage, emptyBoard, rejectMove, replacePage, startMove, startRead, type Board } from "./reconcile.ts";

const row = (n: number, lock_version = 1, state: TaskState = "open"): BoardTask =>
  boardTask({ id: uuid(500 + n), reference: `SYM-${String(n)}`, number: n, lock_version, state });

const FILTER = "{}";
const read = (board: Board, tasks: BoardTask[], options: { startedAt?: number; silent?: boolean } = {}): Board =>
  replacePage(board, boardView({ tasks }), { filterKey: FILTER, startedAt: options.startedAt ?? board.clock + 1, silent: options.silent === true });

const loaded = (...tasks: BoardTask[]): Board => read(emptyBoard, tasks);
const visible = (board: Board): [string, number, string][] => (board.page?.tasks ?? []).map((t) => [t.reference, t.lock_version, t.state]);

describe("moves", () => {
  it("fences with the confirmed lock_version and shows the optimistic state", () => {
    const stale = row(1, 1);
    const { board, move } = startMove(loaded(row(1, 3)), stale, "done");
    expect(move.expectedVersion).toBe(3);
    expect(visible(board)).toEqual([["SYM-1", 3, "done"]]);
  });

  it("falls back to the row's own version before anything is confirmed", () => {
    expect(startMove(emptyBoard, row(1, 4), "done").move.expectedVersion).toBe(4);
  });

  it("records a superseded ACK's version without changing the visible state", () => {
    const first = startMove(loaded(row(1)), row(1), "in_progress");
    const second = startMove(first.board, row(1), "done");
    const acked = acceptMove(second.board, first.move, { id: row(1).id, state: "in_progress", lock_version: 2 });
    expect(visible(acked)).toEqual([["SYM-1", 2, "done"]]);
    expect(startMove(acked, row(1), "blocked").move.expectedVersion).toBe(2);
  });

  it("ignores an ACK older than a confirmed version", () => {
    const { board, move } = startMove(loaded(row(1)), row(1), "in_progress");
    const readback = read(board, [row(1, 3, "done")]);
    expect(visible(acceptMove(readback, move, { id: row(1).id, state: "in_progress", lock_version: 2 }))).toEqual([["SYM-1", 3, "done"]]);
  });

  it("reverts a rejected move to the confirmed row and asks for reconciliation", () => {
    const { board, move } = startMove(loaded(row(1)), row(1), "done");
    const rejected = rejectMove(board, move);
    expect(rejected.reverted).toBe(true);
    expect(visible(rejected.board)).toEqual([["SYM-1", 1, "open"]]);
  });

  it("leaves the newer optimistic state when an earlier move of the task is rejected", () => {
    const first = startMove(loaded(row(1)), row(1), "in_progress");
    const second = startMove(first.board, row(1), "done");
    const rejected = rejectMove(second.board, first.move);
    expect(rejected.reverted).toBe(false);
    expect(visible(rejected.board)).toEqual([["SYM-1", 1, "done"]]);
  });
});

describe("reads that started before a move was acknowledged", () => {
  const acknowledged = () => {
    const started = startRead(loaded(row(1), row(2)));
    const moving = startMove(started.board, row(2), "done");
    return { startedAt: started.startedAt, board: acceptMove(moving.board, moving.move, { id: row(2).id, state: "done", lock_version: 2 }) };
  };

  it.each([
    { name: "carries the old row", response: [row(1), row(2)], expected: [["SYM-1", 1, "open"], ["SYM-2", 2, "done"]] },
    { name: "omits the task", response: [row(1)], expected: [["SYM-2", 2, "done"], ["SYM-1", 1, "open"]] },
  ])("keeps the acknowledged row when the response $name", ({ response, expected }) => {
    const { board, startedAt } = acknowledged();
    expect(visible(read(board, response, { startedAt, silent: true }))).toEqual(expected);
  });

  it.each<[Record<string, string>, boolean]>([
    [{ state: "done" }, true],
    [{ state: "open" }, false],
    [{ mode: "interactive" }, true],
    [{ mode: "gdd" }, false],
    [{ q: " sym-2 " }, true],
    [{ q: "WRITER LOCK" }, true],
    [{ q: "no such task" }, false],
    [{ project_id: uuid(999) }, false],
  ])("re-adds an omitted acknowledged task to a page filtered by %o only if it matches: %s", (filters, kept) => {
    const { board, startedAt } = acknowledged();
    const next = replacePage(board, boardView({ tasks: [row(1)] }), { filterKey: JSON.stringify(filters), startedAt, silent: true });
    expect(visible(next).map(([reference]) => reference)).toEqual(kept ? ["SYM-2", "SYM-1"] : ["SYM-1"]);
  });

  it("does not resurrect a task acknowledged before the read started", () => {
    const later = startRead(acknowledged().board);
    expect(visible(read(later.board, [row(1)], { startedAt: later.startedAt }))).toEqual([["SYM-1", 1, "open"]]);
  });
});

it("updates a task re-served by a later page in place and appends only new ids", () => {
  const next = appendPage(loaded(row(1), row(2)), boardView({ tasks: [row(1, 3, "done"), row(3)] }), FILTER);
  expect(visible(next)).toEqual([["SYM-1", 3, "done"], ["SYM-2", 1, "open"], ["SYM-3", 1, "open"]]);
});

type Op =
  | { readonly op: "read" | "page"; readonly n: number; readonly version: number }
  | { readonly op: "move" }
  | { readonly op: "ack"; readonly version: number }
  | { readonly op: "reject" };

const anyVersion = fc.integer({ min: 1, max: 6 });
const anyOp: fc.Arbitrary<Op> = fc.oneof(
  fc.record({ op: fc.constantFrom("read" as const, "page" as const), n: fc.constantFrom(1, 2), version: anyVersion }),
  fc.record({ op: fc.constant("move" as const) }),
  fc.record({ op: fc.constant("ack" as const), version: anyVersion }),
  fc.record({ op: fc.constant("reject" as const) }),
);

it("never shows an older lock_version of a task than it already showed, in any same-filter interleaving", () => {
  fc.assert(
    fc.property(fc.array(anyOp, { maxLength: 12 }), (ops) => {
      let board = loaded(row(1), row(2));
      const moves: ReturnType<typeof startMove>["move"][] = [];
      const highest = new Map<string, number>();
      for (const step of ops) {
        if (step.op === "read") board = read(board, [row(step.n, step.version)]);
        else if (step.op === "page") board = appendPage(board, boardView({ tasks: [row(step.n, step.version)] }), FILTER);
        else if (step.op === "move") {
          const started = startMove(board, row(1), "done");
          board = started.board;
          moves.push(started.move);
        } else {
          const move = moves.shift();
          if (move === undefined) continue;
          board = step.op === "ack" ? acceptMove(board, move, { id: move.snapshot.id, state: "done", lock_version: step.version }) : rejectMove(board, move).board;
        }
        for (const task of board.page?.tasks ?? []) {
          expect(task.lock_version).toBeGreaterThanOrEqual(highest.get(task.id) ?? 0);
          highest.set(task.id, task.lock_version);
        }
      }
    }),
    { numRuns: 100 },
  );
});
