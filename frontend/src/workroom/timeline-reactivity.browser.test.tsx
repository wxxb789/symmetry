import { captureArtifact, type RerunEvent } from "@solidjs/diagnostics";
import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { expect, it } from "vitest";
import { page } from "vitest/browser";
import { highlighterStats } from "../lib/highlighter.ts";
import { createTestRoom } from "../test-support/room.ts";
import { roomEvent, TURN } from "../test-support/wire.ts";
import { streamChunks } from "./fixture-data.ts";
import { Timeline } from "./timeline.tsx";

const FRAMES = 200;
const TAIL = `stream:${TURN.run_id}:${TURN.turn_id}`;

async function rerunsDuring(action: () => Promise<void>): Promise<RerunEvent[]> {
  const captured = await captureArtifact(action, { scenario: "timeline", attribution: { log: false, historyLimit: 100_000 } });
  return [...(captured.artifact.attribution?.reruns ?? [])];
}

const nextFrame = (): Promise<unknown> => new Promise((resolve) => requestAnimationFrame(resolve));

const rows = (): HTMLElement[] => [...document.querySelectorAll<HTMLElement>("[data-row-key]")];

/** Resolves once no highlight job is outstanding and the DOM has not changed for five frames. */
async function quiet(): Promise<void> {
  let changed = true;
  const observer = new MutationObserver(() => {
    changed = true;
  });
  observer.observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true });
  for (let still = 0; still < 5; still += 1) {
    const { pendingJobs, inFlight } = highlighterStats();
    if (changed || pendingJobs > 0 || inFlight) still = 0;
    changed = false;
    await nextFrame();
  }
  observer.disconnect();
}

it("streaming text never reruns or mutates a mounted non-tail row", async () => {
  await page.viewport(1200, 2000);
  const { room, frame } = createTestRoom({ cutSeq: 100, activeTurns: [TURN] });
  render(() => (
    <div style={{ height: "2000px", display: "flex", "flex-direction": "column" }}>
      <Timeline room={room} scrollKey="reactivity" lens="focused" />
    </div>
  ));
  await expect.poll(() => room.state()).toBe("live");
  const [first, ...chunks] = streamChunks(TURN.run_id, TURN.turn_id, FRAMES + 1);
  room.server.tokenDelta(first as NonNullable<typeof first>);
  frame();
  await expect.poll(() => rows().at(-1)?.dataset["rowKey"]).toBe(TAIL);
  // Highlighting and row measurement land asynchronously: wait until the list stops changing.
  await quiet();
  const settled = rows().filter((row) => row.dataset["rowKey"] !== TAIL);
  expect(settled.length).toBeGreaterThan(3);
  const keys = new Set(settled.map((row) => row.dataset["rowKey"]));

  const mutations: MutationRecord[] = [];
  const observer = new MutationObserver((records) => mutations.push(...records));
  for (const row of settled) observer.observe(row, { subtree: true, childList: true, characterData: true, attributes: true });
  const reruns = await rerunsDuring(async () => {
    for (const chunk of chunks) {
      room.server.tokenDelta(chunk);
      frame();
      flush();
    }
    await nextFrame();
  });
  mutations.push(...observer.takeRecords());
  observer.disconnect();

  expect(reruns.filter((rerun) => rerun.nodeName.startsWith("row:") && keys.has(rerun.nodeName.slice(4)))).toEqual([]);
  expect(mutations).toEqual([]);
  const tail = reruns.filter((rerun) => rerun.nodeName === `row-stream:${TAIL}`).length;
  expect(tail).toBeGreaterThan(0);
  expect(tail).toBeLessThanOrEqual(FRAMES);

  // Positive control, so the empty list above means something: a row whose model changes is attributed.
  const target = settled.at(-1)?.dataset["rowKey"] ?? "";
  const entry = room.view.entries().find((candidate) => candidate.key === target);
  const control = await rerunsDuring(async () => {
    room.server.frame(roomEvent(101, "redaction_applied", { target_event_id: target, target_seq: entry?.seq ?? 0, redaction_version: 1 }));
    flush();
    await nextFrame();
  });
  expect(control.map((rerun) => rerun.nodeName)).toContain(`row:${target}`);
});
