import { describe, expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import type { BoardTask } from "../test-support/portal.ts";
import { board, boardTask } from "../test-support/portal.ts";
import { json, stubFetch } from "../test-support/http.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { uuid } from "../test-support/wire.ts";
import BoardPage from "./board-page.tsx";

const task = (n: number, overrides: Partial<BoardTask> = {}): BoardTask =>
  boardTask({ id: uuid(500 + n), reference: `SYM-${String(n)}`, number: n, title: `Task ${String(n)}`, ...overrides });
const tasks = (from: number, to: number): BoardTask[] => Array.from({ length: to - from + 1 }, (_, i) => task(from + i));

const stateOf = (reference: string) => page.getByRole("combobox", { name: `State for ${reference}` });
const loadMore = () => page.getByRole("button", { name: "Load more tasks" });
const move = async (reference: string, label: string): Promise<void> => {
  await stateOf(reference).click();
  await page.getByRole("option", { name: label }).click();
};

it("toggles between the list and one column section per state", async () => {
  stubFetch({ "GET /portal/api/board": board({ tasks: [task(1), task(2, { state: "done" })] }) });
  renderAtRoute("/portal/projects", () => <BoardPage />);
  await expect.element(page.getByRole("table")).toBeVisible();
  await page.getByRole("radio", { name: "Board" }).click();
  for (const [column, text] of [["Open", "Task 1"], ["Done", "Task 2"], ["Blocked", "Empty"]] as const) {
    await expect.element(page.getByRole("region", { name: column })).toMatchTextContent(text);
  }
});

const blockedOption = async (): Promise<void> => {
  await page.getByRole("combobox", { name: "Filter by state" }).click();
  await page.getByRole("option", { name: "Blocked" }).click();
};

describe("changing the filter", () => {

  it("keeps a late move rejection from restoring the previous filter's rows", async () => {
    const rejection = Promise.withResolvers<Response>();
    const http = stubFetch({
      "GET /portal/api/board": (call) =>
        json(board({ tasks: call.url.includes("state=blocked") ? [task(2, { state: "blocked" })] : [task(1)] })),
      [`PUT /portal/api/tasks/${task(1).id}/state`]: () => rejection.promise,
    });
    renderAtRoute("/portal/projects", () => <BoardPage />);
    await move("SYM-1", "Done");
    await blockedOption();
    await expect.element(stateOf("SYM-2")).toBeVisible();
    rejection.resolve(json({ error: "version_conflict" }, 409));
    await expect.element(page.getByRole("alert")).toMatchTextContent("Could not move SYM-1");
    expect(stateOf("SYM-1").query()).toBeNull();
    await expect.element(stateOf("SYM-2")).toBeVisible();
    expect(http.calls.filter((call) => call.method === "GET")).toHaveLength(2);
  });

  it("hides Load more when the new filter fails, so the old cursor is never sent under it", async () => {
    const http = stubFetch({
      "GET /portal/api/board": (call) =>
        call.url.includes("state=blocked") ? json({ error: "db_timeout" }, 503) : json(board({ tasks: [task(1)], has_more: true, next_cursor: "cursor-a" })),
    });
    renderAtRoute("/portal/projects", () => <BoardPage />);
    await expect.element(loadMore()).toBeVisible();
    await blockedOption();
    await expect.element(page.getByRole("alert")).toMatchTextContent("Failed to load board");
    expect(loadMore().query()).toBeNull();
    expect(http.calls.map((call) => call.url).filter((url) => url.includes("cursor"))).toEqual([]);
  });
});

const scroller = (): HTMLElement => document.querySelector("main > div.overflow-y-auto") as HTMLElement;

it("restores the saved scroll offset, paging forward until a later-page offset is reachable", async () => {
  await page.viewport(1200, 600);
  const first = Promise.withResolvers<Response>();
  const http = stubFetch({
    "GET /portal/api/board": (call) =>
      call.url.includes("cursor=p2") ? json(board({ tasks: tasks(31, 60) })) : first.promise,
  });
  localStorage.setItem("symmetry:scroll:route:board", "1800");

  const mounted = renderAtRoute("/portal/projects", () => (
    <div style={{ height: "600px", display: "flex" }}>
      <BoardPage />
    </div>
  ));
  await expect.poll(() => http.calls.length).toBe(1);
  expect(localStorage.getItem("symmetry:scroll:route:board")).toBe("1800");
  first.resolve(json(board({ tasks: tasks(1, 30), has_more: true, next_cursor: "p2" })));

  await expect.poll(() => scroller().scrollTop).toBe(1800);
  expect(http.calls).toHaveLength(2);
  await userEvent.wheel(scroller(), { delta: { y: -100 } });
  await expect.poll(() => localStorage.getItem("symmetry:scroll:route:board")).toBe("1700");
  mounted.unmount();
  expect(localStorage.getItem("symmetry:scroll:route:board")).toBe("1700");

  first.promise.catch(() => {});
  http.on("GET /portal/api/board", board({ tasks: tasks(1, 60) }));
  renderAtRoute("/portal/projects", () => (
    <div style={{ height: "600px", display: "flex" }}>
      <BoardPage />
    </div>
  ));
  await expect.poll(() => scroller().scrollTop).toBe(1700);
});

it("stops a new task title at the request contract's bound", async () => {
  stubFetch({ "GET /portal/api/board": board({ tasks: [] }) });
  renderAtRoute("/portal/projects", () => <BoardPage />);
  await page.getByRole("button", { name: "New Task" }).click();
  const title = page.getByRole("textbox", { name: "Title" });
  await userEvent.fill(title, "x".repeat(241));
  await expect.element(title).toHaveValue("x".repeat(240));
});
