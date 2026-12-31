import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { page } from "vitest/browser";
import { createTestRoom, type TestRoom } from "../test-support/room.ts";
import { Timeline } from "./timeline.tsx";

const HEAD = 400;
const PREFERENCE = "symmetry:scroll:timeline-test";

/** Mounted while the room still joins, as the route does. */
const mount = ({ room }: TestRoom) =>
  render(() => (
    <div style={{ height: "600px", display: "flex", "flex-direction": "column" }}>
      <Timeline room={room} scrollKey="timeline-test" lens="focused" />
    </div>
  ));

const log = (): HTMLElement => document.querySelector('[role="log"]') as HTMLElement;
const bottomGap = (): number => log().scrollHeight - log().scrollTop - log().clientHeight;
const lastSeq = ({ room }: TestRoom): number | undefined => room.view.entries().at(-1)?.seq;

/** The event row under the viewport's top edge, as `seq` and the distance scrolled into it. */
function topRow({ room }: TestRoom): { seq: number; delta: number } | null {
  const top = log().getBoundingClientRect().top;
  const row = [...log().querySelectorAll<HTMLElement>("[data-row-key]")].find((el) => el.getBoundingClientRect().bottom > top + 1);
  const entry = room.view.entries().find((candidate) => candidate.key === row?.dataset["rowKey"]);
  return row === undefined || entry === undefined ? null : { seq: entry.seq, delta: top - row.getBoundingClientRect().top };
}

/** The top row once the list has rendered and measured the new offset: unchanged over three frames. */
async function settledTopRow(test: TestRoom): Promise<ReturnType<typeof topRow>> {
  let previous = "";
  let unchanged = 0;
  while (unchanged < 3) {
    await new Promise((resolve) => requestAnimationFrame(resolve));
    const row = topRow(test);
    const current = row === null || row.delta < 0 ? "" : JSON.stringify(row);
    unchanged = current !== "" && current === previous ? unchanged + 1 : 0;
    previous = current;
  }
  return topRow(test);
}

describe("jump to latest", () => {
  it("replaces a paged-away window with the live tail, scrolls to its end and follows again", async () => {
    const test = createTestRoom({ cutSeq: HEAD });
    mount(test);
    await expect.poll(() => test.room.state()).toBe("live");
    await expect.poll(bottomGap).toBeLessThan(2);
    expect(await test.room.page({ around: 50 })).toBe(true);
    flush();
    expect(lastSeq(test)).toBeLessThan(HEAD);
    // Scrolling while the new window is still being measured would be overwritten.
    await settledTopRow(test);
    log().scrollTop = 500;
    await page.getByRole("button", { name: "Jump to latest" }).click();
    await expect.poll(() => lastSeq(test)).toBe(HEAD);
    await expect.poll(bottomGap).toBeLessThan(2);
    await expect.poll(() => test.room.diagnostics().followTail).toBe(true);
  });
});

describe("reading position", () => {
  it("is flushed on teardown inside the debounce and restored on remount", async () => {
    const test = createTestRoom({ cutSeq: HEAD });
    const view = mount(test);
    await expect.poll(bottomGap).toBeLessThan(2);
    // The 250 ms debounce cannot fire on its own: only teardown can write the position.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    log().scrollTop -= 3000;
    const left = await settledTopRow(test);
    expect(localStorage.getItem(PREFERENCE)).toBeNull();
    view.unmount();
    vi.useRealTimers();
    const [seq, delta] = (localStorage.getItem(PREFERENCE) ?? "").split(":").map(Number);
    expect(seq).toBe(left?.seq);
    expect(Math.abs((delta as number) - (left?.delta as number))).toBeLessThan(2);

    mount(test);
    await expect.poll(() => topRow(test)?.seq).toBe(seq);
    await expect.poll(() => Math.abs((topRow(test)?.delta ?? 1e6) - (delta as number))).toBeLessThan(2);
  });

  it("loads the history around a position outside the live window", async () => {
    localStorage.setItem(PREFERENCE, "50:10");
    const test = createTestRoom({ cutSeq: HEAD });
    mount(test);
    await expect.poll(() => topRow(test)?.seq).toBe(50);
    await expect.poll(() => Math.abs((topRow(test)?.delta ?? 1e6) - 10)).toBeLessThan(2);
    expect(test.sent.history[0]).toMatchObject({ fromSeq: 1, toSeq: 150 });
  });
});
