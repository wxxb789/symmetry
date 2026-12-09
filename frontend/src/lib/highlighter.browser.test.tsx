import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import "../styles/app.css";
import { RowBody } from "../workroom/rows.tsx";
import { highlighterStats, MAX_PENDING_JOBS, requestHighlight, type HighlightResult } from "./highlighter.ts";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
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

/** Streams `text` one character per flush into a live row; counts Worker dispatches before `closeAt` and in total. */
async function streamDispatches(text: string, closeAt: number, rowKey: string): Promise<{ beforeClose: number; total: number }> {
  const [streamed, setStreamed] = createSignal("");
  render(() => (
    <RowBody model={{ kind: "stream", key: `stream:${rowKey}`, turnKey: rowKey, runId: "r", turnId: rowKey, incomplete: false }} streamText={streamed()} rowKey={`stream:${rowKey}`} />
  ));
  const start = highlighterStats().dispatched;
  let beforeClose = 0;
  for (let end = 1; end <= text.length; end += 1) {
    setStreamed(text.slice(0, end));
    flush();
    if (end < closeAt) beforeClose = highlighterStats().dispatched - start;
  }
  await until(() => !highlighterStats().inFlight && highlighterStats().pendingJobs === 0);
  return { beforeClose, total: highlighterStats().dispatched - start };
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

  it("dispatches an indented top-level fence and a CRLF fence exactly once, at the closing line", async () => {
    const stamp = String(Date.now());
    const indented = `Intro paragraph.\n  \`\`\`ts\n  const indented = "${stamp}";\n  const more = 2;\n  \`\`\`\nProse continues right after the fence.`;
    expect(await streamDispatches(indented, indented.lastIndexOf("  ```\n") + 6, "indented")).toEqual({ beforeClose: 0, total: 1 });
    cleanup();
    const crlf = `Intro paragraph.\r\n\`\`\`ts\r\nconst crlf = "${stamp}";\r\nconst more = 2;\r\n\`\`\`\r\nProse continues right after the fence.`;
    expect(await streamDispatches(crlf, crlf.lastIndexOf("```\r\n") + 5, "crlf")).toEqual({ beforeClose: 0, total: 1 });
  });

  it("never dispatches a fence on a four-space-indented backtick line before its real close", async () => {
    const stamp = String(Date.now());
    const text = `Intro paragraph.\n\n\`\`\`ts\nconst falseClose = "${stamp}";\n    \`\`\`\nconst stillCode = 1;\n\nconst afterBlank = 2;\n\`\`\`\nProse.`;
    expect(await streamDispatches(text, text.lastIndexOf("```\n") + 4, "indented-closer")).toEqual({ beforeClose: 0, total: 1 });
  });

  it("settles a job whose dispatch throws synchronously as plain text and keeps draining the queue", async () => {
    // Ensure the Worker exists, then make its next postMessage throw as a closed port would.
    await highlight("warm", "ts", `const warm = ${String(Date.now())};`);
    vi.spyOn(Worker.prototype, "postMessage").mockImplementationOnce(() => {
      throw new DOMException("worker is gone", "InvalidStateError");
    });
    const failed = highlight("sync-fail", "ts", `const lost = ${String(Date.now())};`);
    const next = highlight("sync-next", "go", `func next${String(Date.now())}() {}`);
    expect(await failed).toBeNull();
    expect((await next)?.flat().map((token) => token.content).join("")).toContain("func next");
    expect(highlighterStats()).toMatchObject({ pendingJobs: 0, inFlight: false, admittedBytes: 0 });
  });

  it("charges blank-line results a positive cache cost that grows with the block", async () => {
    const before = highlighterStats().cacheBytes;
    const blank = "\n".repeat(4096);
    const lines = await highlight("blank", "ts", blank);
    expect(lines?.length).toBeGreaterThan(4096);
    expect(lines?.flat()).toHaveLength(0);
    // Key (the source) plus one array per line: never the 0 bytes the tokens alone would cost.
    expect(highlighterStats().cacheBytes - before).toBeGreaterThanOrEqual(4096 * 2 + 4097 * 32);
  });
});
