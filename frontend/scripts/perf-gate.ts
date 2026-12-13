import { spawn, spawnSync } from "node:child_process";
import os from "node:os";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import type { BrowserContext, Page } from "playwright";

interface TraceEvent {
  name: string;
  cat: string;
  pid: number;
  tid: number;
  ts: number;
  ph: string;
  dur?: number;
}

interface FrameReport {
  name: string;
  frames: number;
  p50: number;
  p95: number;
  p99: number;
  max: number;
  vsyncMs: number;
  observedMedianIntervalMs: number;
  droppedBasis: string;
  droppedFrames: number;
  droppedPct: number;
  window: string;
}

interface AnchorReport {
  name: string;
  cases: number;
  maxPx: number;
  rowWidthsPx?: number[];
  paneWidthsPx?: number[];
}

interface PagingSoak {
  appendedLiveTurns: number;
  windowAfterAppend: string;
  liveTailSeq: number;
  pagedBackToSeq: number;
  turnsPagedOlder: number;
  scrollToTopSteps: number;
  maxWindowEntries: number;
  maxWindowMb: number;
  mountedRows: number;
  highlighter: unknown;
  failed?: true;
}

interface HiddenVisibleSoak {
  visibility: string;
  cycles: Array<{ maxHiddenKb: number; revealToSecondFrameMs: number; tailMatchesStream: boolean; windowEntries: number }>;
  hiddenSecondsPerCycle: number;
  overflow: { hiddenKbAfterOverflow: number; snapshotDue: boolean; recoveredPhase: string; windowEntries: number };
  failed?: true;
}

interface Report {
  environment: Record<string, unknown>;
  frames: FrameReport[];
  anchors: AnchorReport[];
  soak: { paging?: PagingSoak; hiddenVisible?: HiddenVisibleSoak };
  heap: { peakBytes: number; samples: number; peakMb?: number };
  pageErrors?: string[];
  failures?: string[];
}

const root = fileURLToPath(new URL("..", import.meta.url));
const viteBin = path.join(root, "node_modules/vite/bin/vite.js");
const PORT = 4174;
const ORIGIN = `http://127.0.0.1:${String(PORT)}`;
const WARMUP = 50;
const MEASURED = 300;
// Anchor drift is compared unrounded against the declared rule: exactly 0 px.
const LIMITS = { p95: 4.0, p99: 8.0, droppedPct: 1.0, anchorPx: 0, heapMb: 120 };
/** Presentation interval of the declared 60 Hz display; drops are measured against it, not the run's own pace. */
const VSYNC_MS = 1000 / 60;
/** What `droppedFrames` measures: an estimate from callback timing, not compositor presentation feedback. */
const DROPPED_BASIS = "rAF callback gaps against a fixed 60 Hz interval (headless estimate; not compositor presentation data)";
const TRACE_CATEGORIES = ["devtools.timeline", "disabled-by-default-devtools.timeline", "blink.user_timing", "v8"];
// Main-thread slices that are JS, style or layout work. Nested slices are merged by the union.
const WORK = new Set([
  "FunctionCall",
  "EvaluateScript",
  "TimerFire",
  "FireAnimationFrame",
  "FireIdleCallback",
  "EventDispatch",
  "RunMicrotasks",
  "V8.Execute",
  "MajorGC",
  "MinorGC",
  "UpdateLayoutTree",
  "RecalculateStyles",
  "ParseAuthorStyleSheet",
  "Layout",
]);

if (!process.argv.includes("--skip-build")) {
  const build = spawnSync(process.execPath, [viteBin, "build", "--config", "vite.perf.config.ts", "--logLevel", "warn"], { cwd: root, stdio: "inherit" });
  if (build.status !== 0) process.exit(build.status ?? 1);
}
const preview = spawn(process.execPath, [viteBin, "preview", "--config", "vite.perf.config.ts", "--host", "127.0.0.1", "--port", String(PORT), "--strictPort"], {
  cwd: root,
  stdio: ["ignore", "pipe", "inherit"],
});
process.on("exit", () => {
  if (process.platform === "win32" && preview.pid !== undefined) spawnSync("taskkill", ["/pid", String(preview.pid), "/T", "/F"], { stdio: "ignore" });
  else preview.kill();
});
const previewReady = Promise.withResolvers<undefined>();
preview.stdout.on("data", (data: Buffer) => {
  if (String(data).includes(String(PORT))) previewReady.resolve(undefined);
});
preview.on("exit", (code) => previewReady.reject(new Error(`vite preview exited ${String(code)}`)));
await previewReady.promise;

const percentile = (sorted: number[], p: number): number => sorted[Math.min(sorted.length - 1, Math.ceil((p / 100) * sorted.length) - 1)] ?? 0;
const round = (value: number, digits = 2): number => Math.round(value * 10 ** digits) / 10 ** digits;

/** Per-frame union of JS/style/layout slices on the renderer main thread that set the marks. */
function frameWork(trace: Buffer): number[] {
  const events: TraceEvent[] = (JSON.parse(trace.toString("utf8")) as { traceEvents: TraceEvent[] }).traceEvents;
  const marks = events.filter((e) => e.name === "sym:frame" && e.cat.includes("blink.user_timing"));
  const main = marks[0];
  if (main === undefined) throw new Error("no sym:frame marks in trace");
  const bounds = [...new Set(marks.filter((e) => e.pid === main.pid).map((e) => e.ts))].toSorted((a, b) => a - b);
  const intervals: Array<[number, number]> = [];
  const open: number[] = [];
  for (const e of events) {
    if (e.pid !== main.pid || e.tid !== main.tid || !WORK.has(e.name)) continue;
    if (e.ph === "X") intervals.push([e.ts, e.ts + (e.dur ?? 0)]);
    else if (e.ph === "B") open.push(e.ts);
    else if (e.ph === "E") {
      const start = open.pop();
      if (start !== undefined) intervals.push([start, e.ts]);
    }
  }
  const merged: Array<[number, number]> = [];
  for (const [start, end] of intervals.toSorted((a, b) => a[0] - b[0])) {
    const last = merged.at(-1);
    if (last !== undefined && start <= last[1]) last[1] = Math.max(last[1], end);
    else merged.push([start, end]);
  }
  const work: number[] = [];
  let cursor = 0;
  for (let i = 0; i + 1 < bounds.length; i += 1) {
    const from = bounds[i] ?? 0;
    const to = bounds[i + 1] ?? 0;
    let total = 0;
    while (cursor < merged.length && (merged[cursor]?.[1] ?? 0) <= from) cursor += 1;
    for (let j = cursor; j < merged.length; j += 1) {
      const [start, end] = merged[j] ?? [0, 0];
      if (start >= to) break;
      total += Math.min(to, end) - Math.max(from, start);
    }
    work.push(total / 1000);
  }
  return work;
}

function summarize(name: string, work: number[], stamps: number[]): Omit<FrameReport, "window"> {
  const sorted = work.toSorted((a, b) => a - b);
  const deltas = stamps.slice(1).map((t, i) => t - (stamps[i] ?? 0));
  const observed = deltas.toSorted((a, b) => a - b)[Math.floor(deltas.length / 2)] ?? VSYNC_MS;
  const dropped = deltas.reduce((sum, d) => sum + Math.max(0, Math.round(d / VSYNC_MS) - 1), 0);
  return {
    name,
    frames: work.length,
    p50: round(percentile(sorted, 50)),
    p95: round(percentile(sorted, 95)),
    p99: round(percentile(sorted, 99)),
    max: round(sorted.at(-1) ?? 0),
    vsyncMs: round(VSYNC_MS),
    observedMedianIntervalMs: round(observed),
    droppedBasis: DROPPED_BASIS,
    droppedFrames: dropped,
    droppedPct: round((100 * dropped) / (dropped + deltas.length)),
  };
}

const browser = await chromium.launch();
const heap: Report["heap"] = { peakBytes: 0, samples: 0 };
const report: Report = { environment: {}, frames: [], anchors: [], soak: {}, heap };

async function openHarness(context: BrowserContext, { size = { width: 1600, height: 1000 } }: { size?: { width: number; height: number } } = {}) {
  const page = await context.newPage();
  await page.setViewportSize(size);
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  const cdp = await context.newCDPSession(page);
  const timer = setInterval(() => {
    cdp
      .send("Runtime.getHeapUsage")
      .then((result) => {
        // CDP answers with an untyped object; only a numeric `usedSize` extends the peak.
        if ("usedSize" in result && typeof result.usedSize === "number") {
          heap.peakBytes = Math.max(heap.peakBytes, result.usedSize);
        }
        heap.samples += 1;
      })
      .catch(() => undefined);
  }, 100);
  await page.goto(`${ORIGIN}/`, { waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => "__symPerf" in window && window.__symPerf.ready(), null, { timeout: 30_000 });
  await page.evaluate(() => window.__symPerf.settle(5, 300));
  return { page, errors, close: () => clearInterval(timer) };
}

async function measureFrames(page: Page, name: string, opts: { scrollStep?: number } = {}): Promise<FrameReport> {
  await browser.startTracing(page, { categories: TRACE_CATEGORIES });
  const stamps = await page.evaluate((o) => window.__symPerf.runFrames(o), { warmup: WARMUP, measured: MEASURED, ...opts });
  const trace = await browser.stopTracing();
  const result: FrameReport = { ...summarize(name, frameWork(trace), stamps), window: "" };
  const stats = await page.evaluate(() => window.__symPerf.stats());
  result.window = `${String(stats.firstSeq)}..${String(stats.lastSeq)} (${String(stats.entries)} events)`;
  report.frames.push(result);
  console.error(`frames: ${name}: p95 ${String(result.p95)} ms, window ${result.window}`);
  return result;
}

/** Anchor displacement: the row at the viewport top must stay put (or move exactly by a user scroll). */
async function anchorCase(page: Page, name: string, action: () => Promise<unknown>, expectedShift = 0): Promise<number> {
  const before = await page.evaluate(() => window.__symPerf.anchor());
  if (before === null) throw new Error(`${name}: no anchor row`);
  await action();
  await page.evaluate(() => window.__symPerf.settle(4, 250));
  const after = await page.evaluate((key) => window.__symPerf.rowTop(key), before.key);
  if (after === null) throw new Error(`${name}: anchor row ${before.key} unmounted`);
  return Math.abs(after - before.top - expectedShift);
}

function recordAnchor(name: string, displacements: number[]): void {
  report.anchors.push({ name, cases: displacements.length, maxPx: Math.max(...displacements) });
}

/** A transition the gate claims to exercise must actually happen; a no-op would pass every anchor check. */
const transitionFailures: string[] = [];
const soakFailures: string[] = [];
function requireTransition(name: string, ok: boolean, detail: string): void {
  if (!ok) transitionFailures.push(`${name}: ${detail}`);
}

const context = await browser.newContext({ deviceScaleFactor: 1 });
const { page, errors, close } = await openHarness(context);
report.environment = {
  cpu: os.cpus()[0]?.model ?? "unknown",
  cores: os.cpus().length,
  memoryGb: round(os.totalmem() / 2 ** 30, 1),
  platform: `${os.platform()} ${os.release()}`,
  chromium: browser.version(),
  headless: true,
  viewport: "1600x1000 @1x",
  fixture: await page.evaluate(() => window.__symPerf.stats()),
};

// --- Frame work -------------------------------------------------------------------
await page.evaluate(() => window.__symPerf.startStream(60));
await measureFrames(page, "pinned tail, 60 chunks/s stream");
// Scroll up from near the window start so history pages prepend while measuring.
await page.evaluate(() => {
  const scroller = window.__symPerf.scroller();
  if (scroller !== null) scroller.scrollTop = 6000;
});
await page.evaluate(() => window.__symPerf.settle(5, 300));
await measureFrames(page, "upward scroll 40 px/frame + history prepend + unpinned stream", { scrollStep: 40 });
await page.evaluate(() => window.__symPerf.stopStream());

// --- Anchor displacement ---------------------------------------------------------
const toMiddle = () =>
  page.evaluate(async () => {
    const scroller = window.__symPerf.scroller();
    if (scroller !== null) scroller.scrollTop = scroller.scrollHeight / 2;
    await window.__symPerf.settle(5, 300);
  });
await toMiddle();
const upward: number[] = [];
for (let i = 0; i < 20; i += 1) {
  upward.push(
    await anchorCase(
      page,
      "upward scroll",
      () =>
        page.evaluate(() => {
          const scroller = window.__symPerf.scroller();
          if (scroller !== null) scroller.scrollTop -= 150;
        }),
      150,
    ),
  );
}
recordAnchor("upward scroll (20 x 150 px)", upward);

const prepend: number[] = [];
for (let i = 0; i < 5; i += 1) {
  await page.evaluate(async () => {
    window.__symPerf.holdHistory();
    const scroller = window.__symPerf.scroller();
    if (scroller !== null) scroller.scrollTop = 400;
    await window.__symPerf.settle(4, 250);
  });
  const firstSeq = await page.evaluate(() => window.__symPerf.stats().firstSeq);
  prepend.push(await anchorCase(page, "history prepend", () => page.evaluate(() => window.__symPerf.releaseHistory())));
  const after = await page.evaluate(() => window.__symPerf.stats().firstSeq);
  if (after >= firstSeq) throw new Error(`history prepend did not page (firstSeq ${String(firstSeq)} -> ${String(after)})`);
}
recordAnchor("history prepend (5 x 100 events)", prepend);

await toMiddle();
const resize: number[] = [];
resize.push(await anchorCase(page, "width resize", () => page.setViewportSize({ width: 1000, height: 1000 })));
resize.push(await anchorCase(page, "width resize", () => page.setViewportSize({ width: 1600, height: 1000 })));
resize.push(await anchorCase(page, "width resize", () => page.setViewportSize({ width: 1280, height: 800 })));
await page.setViewportSize({ width: 1600, height: 1000 });
recordAnchor("container width resize (1600 -> 1000 -> 1600 -> 1280)", resize);

// At 1280 px the open inspector narrows the timeline below the reading measure, so toggling it reflows rows.
await page.setViewportSize({ width: 1280, height: 1000 });
await toMiddle();
const inspector: number[] = [];
const layouts = [await page.evaluate(() => window.__symPerf.layout())];
for (let i = 0; i < 4; i += 1) {
  inspector.push(await anchorCase(page, "inspector collapse/expand", () => page.evaluate(() => window.__symPerf.toggleInspector())));
  layouts.push(await page.evaluate(() => window.__symPerf.layout()));
}
for (let i = 1; i < layouts.length; i += 1) {
  const before = layouts[i - 1];
  const after = layouts[i];
  if (before === undefined || after === undefined) continue;
  const collapsed = after.inspectorWidth === 0;
  requireTransition(
    `inspector toggle ${String(i)}`,
    collapsed !== (before.inspectorWidth === 0) && after.timelineWidth !== before.timelineWidth && after.rowWidth !== before.rowWidth,
    `pane ${String(before.inspectorWidth)} -> ${String(after.inspectorWidth)}, timeline ${String(before.timelineWidth)} -> ${String(after.timelineWidth)} px, row ${String(before.rowWidth)} -> ${String(after.rowWidth)} px`,
  );
}
report.anchors.push({
  name: "inspector collapse/expand from the keyboard at 1280 px (2 x collapse + reopen; rows reflow)",
  cases: inspector.length,
  maxPx: Math.max(...inspector),
  rowWidthsPx: layouts.map((layout) => round(layout.rowWidth)),
  paneWidthsPx: layouts.map((layout) => layout.inspectorWidth),
});
await page.setViewportSize({ width: 1600, height: 1000 });

await toMiddle();
const rows: number[] = [];
for (const side of [-1, 1] as const) {
  let expandedKey: string | null = null;
  for (let i = 0; i < 4; i += 1) {
    // The toggle+measure page call runs inside the action callback, so the result is carried out on an object.
    const resizeOutcome: { row: { key: string; before: number; after: number } | null } = { row: null };
    rows.push(
      await anchorCase(page, "row expand/collapse", async () => {
        resizeOutcome.row = await page.evaluate((s) => window.__symPerf.toggleRowExpansion(s, 240), side);
      }),
    );
    // Even actions expand a neighbour by exactly +240 px; odd actions collapse that same neighbour by -240 px.
    const expected = i % 2 === 0 ? 240 : -240;
    const step = resizeOutcome.row;
    const delta = step === null ? Number.NaN : step.after - step.before;
    requireTransition(
      `row ${side < 0 ? "above" : "below"} anchor expand/collapse ${String(i + 1)}`,
      Math.abs(delta - expected) < 0.5 && (expected > 0 || step?.key === expandedKey),
      `neighbour ${String(step?.key)} content height ${String(step?.before)} -> ${String(step?.after)} px (expected ${expected > 0 ? "+" : ""}${String(expected)} px on ${String(expected > 0 ? step?.key : expandedKey)})`,
    );
    if (expected > 0) expandedKey = step?.key ?? null;
  }
}
recordAnchor("row expand/collapse by 240 px (4 x above + 4 x below the anchor row)", rows);

await toMiddle();
const density: number[] = [];
for (const scale of [1.1, 1.2, 0.9, 1]) density.push(await anchorCase(page, "text density", () => page.evaluate((s) => window.__symPerf.setTextScale(s), scale)));
recordAnchor("dynamic text size 1.0 -> 1.1 -> 1.2 -> 0.9 -> 1.0", density);

await toMiddle();
const growth: number[] = [];
await page.evaluate(() => window.__symPerf.startStream(60));
for (let i = 0; i < 6; i += 1) {
  growth.push(
    await anchorCase(page, "unpinned tail growth", async () => {
      await page.evaluate(() => window.__symPerf.appendLive(10));
      await page.waitForTimeout(500);
    }),
  );
}
await page.evaluate(() => window.__symPerf.stopStream());
recordAnchor("unpinned tail growth (60 chunks/s + 60 appended events)", growth);

// Web fonts held back until the timeline has rendered with fallback metrics.
{
  const fontContext = await browser.newContext({ deviceScaleFactor: 1 });
  const fontGate = Promise.withResolvers<undefined>();
  await fontContext.route("**/*.woff2", async (route) => {
    await fontGate.promise;
    await route.continue();
  });
  const fontPage = await openHarness(fontContext);
  await fontPage.page.evaluate(async () => {
    const scroller = window.__symPerf.scroller();
    if (scroller !== null) scroller.scrollTop = scroller.scrollHeight / 2;
    await window.__symPerf.settle(5, 300);
  });
  const pending = await fontPage.page.evaluate(() => document.fonts.status);
  const fontShift = await anchorCase(fontPage.page, "font load", async () => {
    fontGate.resolve(undefined);
    await fontPage.page.evaluate(async () => {
      await document.fonts.ready;
    });
  });
  recordAnchor(`web-font load (fonts.status before release: ${pending})`, [fontShift]);
  errors.push(...fontPage.errors);
  fontPage.close();
  await fontContext.close();
}

// --- 10,000-turn paging soak -----------------------------------------------------
{
  let maxEntries = 0;
  let maxWindowBytes = 0;
  await page.evaluate(async () => {
    await window.__symPerf.jumpToLatest();
    await window.__symPerf.settle(3, 200);
    window.__symPerf.scroller()?.scrollTo({ top: 1e9 });
    await window.__symPerf.settle(3, 200);
  });
  const startTail = await page.evaluate(() => window.__symPerf.stats());
  if (startTail.hasNewer) throw new Error("paging soak: window is not at the live tail");
  for (let batch = 0; batch < 50; batch += 1) {
    const stats = await page.evaluate(async () => {
      window.__symPerf.appendLive(200);
      await window.__symPerf.settle(1, 0);
      return window.__symPerf.stats();
    });
    maxEntries = Math.max(maxEntries, stats.entries);
    maxWindowBytes = Math.max(maxWindowBytes, stats.windowBytes);
  }
  const afterAppend = await page.evaluate(() => window.__symPerf.stats());
  const liveTail = afterAppend.contiguousSeq;
  let pages = 0;
  for (; pages < 400; pages += 1) {
    const stats = await page.evaluate(async () => {
      const scroller = window.__symPerf.scroller();
      if (scroller !== null) scroller.scrollTop = 0;
      await window.__symPerf.settle(2, 30);
      return window.__symPerf.stats();
    });
    maxEntries = Math.max(maxEntries, stats.entries);
    maxWindowBytes = Math.max(maxWindowBytes, stats.windowBytes);
    if (stats.firstSeq <= liveTail - 10_000) break;
  }
  const end = await page.evaluate(() => window.__symPerf.stats());
  const paging: PagingSoak = {
    appendedLiveTurns: liveTail - startTail.contiguousSeq,
    windowAfterAppend: `${String(afterAppend.firstSeq)}..${String(afterAppend.lastSeq)}`,
    liveTailSeq: liveTail,
    pagedBackToSeq: end.firstSeq,
    turnsPagedOlder: liveTail - end.firstSeq,
    scrollToTopSteps: pages + 1,
    maxWindowEntries: maxEntries,
    maxWindowMb: round(maxWindowBytes / 2 ** 20),
    mountedRows: end.mountedRows,
    highlighter: end.highlighter,
  };
  report.soak.paging = paging;
  if (maxEntries > 600 || maxWindowBytes > 8 * 2 ** 20 || liveTail - end.firstSeq < 10_000) {
    paging.failed = true;
    soakFailures.push("10,000-turn paging bounds");
  }
}

// --- Hidden / visible tab soak ---------------------------------------------------
{
  await page.evaluate(async () => {
    window.__symPerf.scroller()?.scrollTo({ top: 1e9 });
    await window.__symPerf.settle(3, 200);
  });
  const cycles: HiddenVisibleSoak["cycles"] = [];
  await page.evaluate(() => window.__symPerf.startStream(60));
  for (let cycle = 0; cycle < 3; cycle += 1) {
    await page.evaluate(() => window.__symPerf.setHidden(true));
    let maxHiddenBytes = 0;
    for (let tick = 0; tick < 8; tick += 1) {
      await page.waitForTimeout(500);
      const stats = await page.evaluate(() => {
        window.__symPerf.appendLive(25);
        return window.__symPerf.stats();
      });
      maxHiddenBytes = Math.max(maxHiddenBytes, stats.hiddenBytes);
    }
    const reveal = await page.evaluate(async () => {
      window.__symPerf.stopStream();
      const started = performance.now();
      window.__symPerf.setHidden(false);
      await window.__symPerf.settle(2, 0);
      return { revealMs: performance.now() - started, streamed: window.__symPerf.streamedChars(), stats: window.__symPerf.stats() };
    });
    await page.evaluate(() => window.__symPerf.startStream(60));
    cycles.push({
      maxHiddenKb: round(maxHiddenBytes / 1024),
      revealToSecondFrameMs: round(reveal.revealMs),
      tailMatchesStream: reveal.stats.streamLength === reveal.streamed,
      windowEntries: reveal.stats.entries,
    });
  }
  await page.evaluate(() => window.__symPerf.stopStream());
  // Overflow cycle: 1 MiB of stream text while hidden must stay capped and recover through one snapshot.
  const overflow = await page.evaluate(async () => {
    window.__symPerf.setHidden(true);
    window.__symPerf.appendLive(5);
    window.__symPerf.floodStream(1024 * 1024);
    const hidden = window.__symPerf.stats();
    window.__symPerf.setHidden(false);
    await window.__symPerf.settle(3, 200);
    return { hidden, visible: window.__symPerf.stats() };
  });
  const hiddenVisible: HiddenVisibleSoak = {
    visibility: "synthetic: document.visibilityState override + visibilitychange (headless tabs are never backgrounded)",
    cycles,
    hiddenSecondsPerCycle: 4,
    overflow: {
      hiddenKbAfterOverflow: round(overflow.hidden.hiddenBytes / 1024),
      snapshotDue: overflow.hidden.needsSnapshot,
      recoveredPhase: overflow.visible.phase,
      windowEntries: overflow.visible.entries,
    },
  };
  report.soak.hiddenVisible = hiddenVisible;
  const overflowRecovered = overflow.hidden.needsSnapshot && overflow.hidden.hiddenBytes <= 256 * 1024 && overflow.visible.phase === "live" && !overflow.visible.needsSnapshot;
  if (cycles.some((cycle) => cycle.maxHiddenKb > 256 || !cycle.tailMatchesStream) || !overflowRecovered) {
    hiddenVisible.failed = true;
    soakFailures.push("hidden/visible soak");
  }
}

close();
await context.close();
await browser.close();

heap.peakMb = round(heap.peakBytes / 2 ** 20);
report.pageErrors = errors;
const failures: string[] = [];
for (const frame of report.frames) {
  if (frame.p95 >= LIMITS.p95) failures.push(`${frame.name}: p95 ${String(frame.p95)} ms`);
  if (frame.p99 >= LIMITS.p99) failures.push(`${frame.name}: p99 ${String(frame.p99)} ms`);
  if (frame.droppedPct >= LIMITS.droppedPct) failures.push(`${frame.name}: dropped ${String(frame.droppedPct)}%`);
}
for (const anchor of report.anchors) if (anchor.maxPx > LIMITS.anchorPx) failures.push(`${anchor.name}: ${String(anchor.maxPx)} px`);
if (heap.peakMb >= LIMITS.heapMb) failures.push(`peak heap ${String(heap.peakMb)} MB`);
failures.push(...transitionFailures, ...soakFailures);
if (errors.length > 0) failures.push(`${String(errors.length)} page errors`);
report.failures = failures;
console.log(JSON.stringify(report, null, 2));
console.log(failures.length === 0 ? "perf gate: PASS" : `perf gate: FAIL\n  ${failures.join("\n  ")}`);
process.exit(failures.length === 0 ? 0 : 1);
