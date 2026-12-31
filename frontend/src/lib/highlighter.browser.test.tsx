import { describe, expect, it, vi } from "vitest";
import { highlighterStats, MAX_PENDING_JOBS, requestHighlight, type HighlightResult, type HighlightTicket } from "./highlighter.ts";

/** Requests a highlight; `result` resolves with whatever the block ends up showing. */
function highlight(blockId: string, lang: string, code: string): { ticket: HighlightTicket; result: Promise<HighlightResult> } {
  const { promise, resolve } = Promise.withResolvers<HighlightResult>();
  const ticket = requestHighlight(blockId, lang, code, resolve);
  if (ticket.cached !== undefined) resolve(ticket.cached);
  return { ticket, result: promise };
}

/** The cache bytes one all-blank block of `lines` lines is charged. */
async function blankCost(lines: number): Promise<number> {
  const before = highlighterStats().cacheBytes;
  const result = await highlight(`blank${String(lines)}`, "ts", "\n".repeat(lines)).result;
  expect(result?.flat()).toEqual([]);
  return highlighterStats().cacheBytes - before;
}

const textOf = (lines: HighlightResult): string | undefined => lines?.flat().map((token) => token.content).join("");

// The token cache outlives a test, so every test highlights sources of its own.
describe("highlighter", () => {
  it("shows unknown and prototype-named fence languages as plain text and keeps serving", async () => {
    const results = await Promise.all(
      ["constructor", "__proto__", "toString", "nosuchlang", "ts"].map((lang) => highlight(lang, lang, "const answer = 42;").result),
    );
    expect(results.slice(0, 4)).toEqual([null, null, null, null]);
    expect(textOf(results[4] ?? null)).toBe("const answer = 42;");
  });

  it("bounds queued plus dispatched jobs and never calls back a cancelled queued one", async () => {
    let cancelledCalls = 0;
    const jobs = Array.from({ length: MAX_PENDING_JOBS + 8 }, (_, i) => highlight(`q${String(i)}`, "go", `var q${String(i)} = 0`));
    const last = requestHighlight("cancelled", "go", "var cancelled = 0", () => {
      cancelledCalls += 1;
    });
    const { pendingJobs, inFlight } = highlighterStats();
    expect(pendingJobs + Number(inFlight)).toBe(MAX_PENDING_JOBS);

    last.cancel();
    expect(highlighterStats().pendingJobs).toBe(pendingJobs - 1);
    await Promise.all(jobs.map((job) => job.result));
    await highlight("after", "go", "var after = 0").result;
    expect(cancelledCalls).toBe(0);
  });

  it("settles a job whose dispatch throws as plain text, releases it and keeps draining", async () => {
    await highlight("warm", "ts", "const warm = 1;").result;
    vi.spyOn(Worker.prototype, "postMessage").mockImplementationOnce(() => {
      throw new DOMException("worker is gone", "InvalidStateError");
    });
    const failed = highlight("throws", "ts", "const lost = 1;").result;
    const next = highlight("next", "go", "var next = 1").result;
    expect(await failed).toBeNull();
    expect(textOf(await next)).toBe("var next = 1");
    expect(highlighterStats()).toMatchObject({ pendingJobs: 0, inFlight: false, admittedBytes: 0 });
  });

  it("charges the cache for blank results, more for a bigger block", async () => {
    const small = await blankCost(16);
    expect(small).toBeGreaterThan(0);
    expect(await blankCost(1024)).toBeGreaterThan(small);
  });
});
