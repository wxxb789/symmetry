import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import "../styles/app.css";
import { RowBody } from "../workroom/rows.tsx";
import { highlighterStats, MAX_PENDING_JOBS, requestHighlight, type HighlightResult } from "./highlighter.ts";

afterEach(() => {
  cleanup();
});

function highlight(blockId: string, lang: string, code: string): Promise<HighlightResult> {
  const { promise, resolve } = Promise.withResolvers<HighlightResult>();
  const ticket = requestHighlight(blockId, lang, code, resolve);
  if (ticket.cached !== undefined) resolve(ticket.cached);
  return promise;
}

async function until(check: () => boolean, ms = 5000): Promise<void> {
  const deadline = performance.now() + ms;
  while (!check()) {
    if (performance.now() > deadline) throw new Error("condition not reached");
    const { promise, resolve } = Promise.withResolvers<undefined>();
    setTimeout(resolve, 10);
    await promise;
  }
}

describe("highlighter worker", () => {
  it("answers inherited or unknown fence languages with plain text and keeps serving later jobs", async () => {
    const results = await Promise.all([
      highlight("b1", "constructor", "x = 1"),
      highlight("b2", "__proto__", "x = 2"),
      highlight("b3", "toString", "x = 3"),
      highlight("b4", "ts", "const answer: number = 42;"),
    ]);
    expect(results.slice(0, 3)).toEqual([null, null, null]);
    expect(results[3]?.flat().map((token) => token.content).join("")).toBe("const answer: number = 42;");
    expect(highlighterStats()).toMatchObject({ pendingJobs: 0, inFlight: false });
  });

  it("counts the dispatched job against the pending bounds and withdraws a cancelled job", async () => {
    const settled: string[] = [];
    const tickets = Array.from({ length: MAX_PENDING_JOBS + 8 }, (_, i) =>
      requestHighlight(`q${String(i)}`, "go", `func f${String(i)}() int { return ${String(i)} }`, () => settled.push(`q${String(i)}`)),
    );
    const stats = highlighterStats();
    expect(stats.pendingJobs + (stats.inFlight ? 1 : 0)).toBeLessThanOrEqual(MAX_PENDING_JOBS);
    const last = tickets.at(-1);
    last?.cancel();
    expect(highlighterStats().pendingJobs).toBe(stats.pendingJobs - 1);
    await until(() => !highlighterStats().inFlight && highlighterStats().pendingJobs === 0);
    expect(settled).not.toContain(`q${String(MAX_PENDING_JOBS + 7)}`);
    expect(settled).toHaveLength(MAX_PENDING_JOBS + 7);
  });

  it("dispatches a streamed fence once, at its closing line, through prose and mixed delimiters", async () => {
    const body = Array.from({ length: 120 }, (_, i) => `const v${String(i)} = "${String(i)}"; // stream-${String(Date.now())}`);
    body.splice(60, 0, "~~~", "``", "```ts");
    const text = `Intro paragraph.\n\`\`\`ts\n${body.join("\n")}\n\`\`\`\nProse continues right after the fence and keeps streaming for a while.`;
    const [streamed, setStreamed] = createSignal("");
    render(() => (
      <RowBody model={{ kind: "stream", key: "stream:r:t", turnKey: "r:t", runId: "r", turnId: "t", incomplete: false }} streamText={streamed()} rowKey="stream:r:t" />
    ));
    const before = highlighterStats().dispatched;
    const closeAt = text.lastIndexOf("```\n") + 4;
    for (let end = 8; end < text.length + 8; end += 8) {
      setStreamed(text.slice(0, Math.min(end, text.length)));
      flush();
      if (end < closeAt) expect(highlighterStats().dispatched).toBe(before);
    }
    await until(() => document.querySelector(".shiki-token") !== null);
    expect(highlighterStats().dispatched).toBe(before + 1);
    expect(document.querySelectorAll(".code-well")).toHaveLength(1);
  });
});
