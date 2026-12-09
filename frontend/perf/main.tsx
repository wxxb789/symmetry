// Gate 4 harness: the production build of the real shell + Workroom page over the
// deterministic 5,000-row fixture. scripts/perf-gate.mjs drives it through
// `window.__symPerf`; nothing here ships in the Phoenix bundle (vite.perf.config.ts
// builds it into its own directory).
import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "../src/styles/app.css";
import { render } from "@solidjs/web";
import { streamChunks } from "../src/workroom/fixture-data.ts";
import { advanceFixtureCut, createFixtureSource } from "../src/workroom/fixture-source.ts";
import { FixtureWorkroom } from "../src/workroom/fixture-workroom.tsx";
import type { WorkroomSource } from "../src/workroom/source.ts";
import { highlighterStats } from "../src/lib/highlighter.ts";

const CUT = 5000;
const LIVE = { run_id: "run-live", turn_id: "t-live" };
let source: WorkroomSource | undefined;
let streamTimer: number | undefined;
let chunkIndex = 0;
const chunks = streamChunks(LIVE.run_id, LIVE.turn_id, 20_000);
let historyGate: PromiseWithResolvers<undefined> | null = null;

const nextFrame = (): Promise<number> => new Promise((resolve) => requestAnimationFrame(resolve));

/** The mounted row that contains the scroller's top edge: the row a reader is anchored on. */
function anchorRow(): { key: string; top: number } | null {
  const scroller = document.querySelector('[role="log"]');
  if (scroller === null) return null;
  const edge = scroller.getBoundingClientRect().top;
  for (const row of document.querySelectorAll<HTMLElement>("[data-row-key]")) {
    const rect = row.getBoundingClientRect();
    if (rect.top <= edge && rect.bottom > edge) return { key: row.dataset["rowKey"] ?? "", top: rect.top };
  }
  return null;
}

function setVisibility(hidden: boolean): void {
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => (hidden ? "hidden" : "visible") });
  Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
  document.dispatchEvent(new Event("visibilitychange"));
}

const api = {
  ready: () => source?.state() === "live" && document.querySelector("[data-row-key]") !== null,
  scroller: (): HTMLElement | null => document.querySelector('[role="log"]'),
  /** 60 chunks/sec × 48 B into the live tail turn (closed fences included). */
  startStream: (perSecond = 60) => {
    window.clearInterval(streamTimer);
    streamTimer = window.setInterval(() => {
      const chunk = chunks[chunkIndex++];
      if (chunk === undefined || source === undefined) return;
      source.channel.receiveTokenDelta(chunk);
      source.view.sync();
    }, 1000 / perSecond);
  },
  stopStream: () => window.clearInterval(streamTimer),
  /** UTF-16 length streamed into the live turn so far (what the tail must show once flushed). */
  streamedChars: () => chunks.slice(0, chunkIndex).reduce((sum, chunk) => sum + chunk.text.length, 0),
  /**
   * Drives `warmup + measured` animation frames, marking each measured frame start with
   * `sym:frame` (read back from the trace) and optionally scrolling up `scrollStep` px per
   * frame. Resolves with the rAF timestamps of the measured frames plus a closing one.
   */
  runFrames: (opts: { warmup: number; measured: number; scrollStep?: number }): Promise<number[]> =>
    new Promise((resolve) => {
      const scroller = api.scroller();
      const stamps: number[] = [];
      let frame = 0;
      const tick = (time: number): void => {
        if (frame >= opts.warmup) {
          performance.mark("sym:frame");
          stamps.push(time);
        }
        if (frame === opts.warmup + opts.measured) {
          resolve(stamps);
          return;
        }
        if (opts.scrollStep !== undefined && scroller !== null) scroller.scrollTop -= opts.scrollStep;
        frame += 1;
        requestAnimationFrame(tick);
      };
      requestAnimationFrame(tick);
    }),
  /** Waits `frames` animation frames plus `ms` (virtual-core's isScrolling reset is 150 ms). */
  settle: async (frames = 3, ms = 200): Promise<void> => {
    for (let i = 0; i < frames; i += 1) await nextFrame();
    await new Promise((resolve) => setTimeout(resolve, ms));
    for (let i = 0; i < frames; i += 1) await nextFrame();
  },
  anchor: anchorRow,
  rowTop: (key: string): number | null => document.querySelector(`[data-row-key="${CSS.escape(key)}"]`)?.getBoundingClientRect().top ?? null,
  /** Holds history pages until released, so a prepend can be observed on its own. */
  holdHistory: () => {
    historyGate = Promise.withResolvers<undefined>();
  },
  releaseHistory: () => {
    historyGate?.resolve(undefined);
    historyGate = null;
  },
  setHidden: setVisibility,
  /** What the "Jump to latest" pill does while the window is paged away from the tail. */
  jumpToLatest: () => source?.channel.connect(),
  /** Ends the live turn with its committed message and starts a fresh one. */
  rollTurn: () => {
    if (source === undefined) return;
    advanceFixtureCut(source, source.channel.contiguousSeq + 1);
  },
  appendLive: (count: number) => {
    if (source !== undefined) advanceFixtureCut(source, source.channel.contiguousSeq + count);
  },
  stats: () => ({
    entries: source?.channel.entries.length ?? 0,
    windowBytes: source?.channel.windowBytes ?? 0,
    firstSeq: source?.channel.entries[0]?.seq ?? 0,
    lastSeq: source?.channel.entries.at(-1)?.seq ?? 0,
    contiguousSeq: source?.channel.contiguousSeq ?? 0,
    hasNewer: source?.channel.hasNewer ?? false,
    hidden: source?.channel.hidden ?? false,
    hiddenBytes: source?.channel.hiddenBufferedBytes() ?? 0,
    streamLength: source?.channel.streamingBuffers.get(`${LIVE.run_id}:${LIVE.turn_id}`)?.text.length ?? 0,
    mountedRows: document.querySelectorAll("[data-row-key]").length,
    highlighter: highlighterStats(),
  }),
};

declare global {
  interface Window {
    __symPerf: typeof api;
  }
}
window.__symPerf = api;

const root = document.getElementById("root");
if (root !== null) {
  render(
    () => (
      <FixtureWorkroom
        source={() => {
          const fixture = createFixtureSource({ cutSeq: CUT, activeTurns: [LIVE] });
          source = {
            ...fixture,
            history: async (fromSeq, toSeq) => {
              await historyGate?.promise;
              return fixture.history(fromSeq, toSeq);
            },
          };
          return source;
        }}
      />
    ),
    root,
  );
}
