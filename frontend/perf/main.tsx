import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "../src/styles/app.css";
import { render } from "@solidjs/web";
import { streamChunks } from "../src/workroom/fixture-data.ts";
import { advanceFixtureCut, createFixtureRoom, type FixtureRoom } from "../src/workroom/fixture-room.ts";
import { FixtureWorkroom } from "../src/workroom/fixture-workroom.tsx";
import { highlighterStats } from "../src/lib/highlighter.ts";
import { markdownCacheStats } from "../src/lib/markdown-lex.ts";
import { applyTextScale } from "../src/shell/theme.ts";

const CUT = 5000;
const LIVE = { run_id: "run-live", turn_id: "t-live" };
let room: FixtureRoom | undefined;
let streamTimer: number | undefined;
let chunkIndex = 0;
const chunks = streamChunks(LIVE.run_id, LIVE.turn_id, 20_000);
let historyGate: PromiseWithResolvers<undefined> | null = null;

const nextFrame = (): Promise<number> => new Promise((resolve) => requestAnimationFrame(resolve));

/**
 * The mounted row that contains the scroller's top edge: the row a reader is anchored on. Positions are
 * relative to the scroller's top edge (chrome above it may change height with text size).
 */
function anchorRow(): { key: string; top: number } | null {
  const scroller = document.querySelector('[role="log"]');
  if (scroller === null) return null;
  const edge = scroller.getBoundingClientRect().top;
  for (const row of document.querySelectorAll<HTMLElement>("[data-row-key]")) {
    const rect = row.getBoundingClientRect();
    if (rect.top <= edge && rect.bottom > edge) return { key: row.dataset["rowKey"] ?? "", top: rect.top - edge };
  }
  return null;
}

function setVisibility(hidden: boolean): void {
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => (hidden ? "hidden" : "visible") });
  Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
  document.dispatchEvent(new Event("visibilitychange"));
}

const api = {
  ready: () => room?.state() === "live" && document.querySelector("[data-row-key]") !== null,
  scroller: (): HTMLElement | null => document.querySelector('[role="log"]'),
  /** 60 chunks/sec × 48 B into the live tail turn (closed fences included). */
  startStream: (perSecond = 60) => {
    window.clearInterval(streamTimer);
    streamTimer = window.setInterval(() => {
      const chunk = chunks[chunkIndex++];
      if (chunk === undefined || room === undefined) return;
      room.server.tokenDelta(chunk);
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
  rowTop: (key: string): number | null => {
    const row = document.querySelector(`[data-row-key="${CSS.escape(key)}"]`);
    const scroller = api.scroller();
    return row === null || scroller === null ? null : row.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
  },
  /** Holds history pages until released, so a prepend can be observed on its own. */
  holdHistory: () => {
    historyGate = Promise.withResolvers<undefined>();
  },
  releaseHistory: () => {
    historyGate?.resolve(undefined);
    historyGate = null;
  },
  setHidden: setVisibility,
  /** What the "Jump to latest" pill does while the window is paged away from the tail: an explicit tail-window request. */
  jumpToLatest: async (): Promise<boolean> => (room === undefined ? false : room.page("tail")),
  /** Collapses or reopens the inspector from the keyboard (changes the timeline width). */
  toggleInspector: () => {
    const splitter = document.querySelector<HTMLElement>('[role="separator"][aria-label="Resize inspector"]');
    splitter?.focus();
    splitter?.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
  },
  /** Inspector pane width as the splitter announces it (0 collapsed), the timeline width and the anchor row's reading width. */
  layout: () => {
    const splitter = document.querySelector('[role="separator"][aria-label="Resize inspector"]');
    const anchor = anchorRow();
    const row = anchor === null ? null : document.querySelector(`[data-row-key="${CSS.escape(anchor.key)}"]`)?.firstElementChild;
    return {
      inspectorWidth: Number(splitter?.getAttribute("aria-valuenow") ?? Number.NaN),
      timelineWidth: api.scroller()?.clientWidth ?? 0,
      rowWidth: row?.getBoundingClientRect().width ?? 0,
      rowHeight: row?.getBoundingClientRect().height ?? 0,
    };
  },
  /**
   * Expands (or collapses again) the mounted row just above (`side` -1) or below (+1) the anchor row by
   * `px` of content, as an expandable row would; resolves the resized row's key and its content height
   * measured before and after the change.
   */
  toggleRowExpansion: (side: -1 | 1, px: number): { key: string; before: number; after: number } | null => {
    const anchor = anchorRow();
    const anchorElement = anchor === null ? null : document.querySelector(`[data-row-key="${CSS.escape(anchor.key)}"]`);
    const sibling = side < 0 ? anchorElement?.previousElementSibling : anchorElement?.nextElementSibling;
    const content = sibling instanceof HTMLElement ? sibling.firstElementChild : null;
    if (!(sibling instanceof HTMLElement) || content === null) return null;
    const before = content.getBoundingClientRect().height;
    const existing = content.querySelector("[data-perf-expansion]");
    if (existing === null) {
      const expansion = document.createElement("div");
      expansion.dataset["perfExpansion"] = "";
      expansion.style.height = `${String(px)}px`;
      content.append(expansion);
    } else existing.remove();
    return { key: sibling.dataset["rowKey"] ?? "", before, after: content.getBoundingClientRect().height };
  },
  /** Dynamic Text Size (density) as the shell applies it. */
  setTextScale: (scale: number) => applyTextScale(scale),
  /** Pushes `bytes` of hidden-tab stream text in 16 KiB chunks (drives the hidden buffer past its cap). */
  floodStream: (bytes: number) => {
    if (room === undefined) return;
    for (let sent = 0; sent < bytes; sent += 16 * 1024) {
      const chunk = chunks[chunkIndex++];
      if (chunk === undefined) return;
      room.server.tokenDelta({ ...chunk, text: "x".repeat(16 * 1024) });
    }
  },
  appendLive: (count: number) => {
    if (room !== undefined) advanceFixtureCut(room, room.diagnostics().roomSeq + count);
  },
  stats: () => {
    const window = room?.view.peekWindow();
    const diagnostics = room?.diagnostics();
    return {
      entries: window?.entries.length ?? 0,
      windowBytes: diagnostics?.windowBytes ?? 0,
      firstSeq: window?.entries[0]?.seq ?? 0,
      lastSeq: window?.entries.at(-1)?.seq ?? 0,
      contiguousSeq: diagnostics?.roomSeq ?? 0,
      hasNewer: window?.hasNewer ?? false,
      hidden: diagnostics?.hidden ?? false,
      phase: diagnostics?.phase ?? "idle",
      needsSnapshot: diagnostics?.needsSnapshotOnVisible ?? false,
      hiddenBytes: diagnostics?.hiddenBytes ?? 0,
      hiddenChunks: diagnostics?.hiddenChunks ?? 0,
      streamLength: diagnostics?.streamBufferChars ?? 0,
      mountedRows: document.querySelectorAll("[data-row-key]").length,
      highlighter: highlighterStats(),
      markdownCache: markdownCacheStats(),
    };
  },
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
        room={() => {
          room = createFixtureRoom({
            cutSeq: CUT,
            activeTurns: [LIVE],
            transport: (base) => ({
              ...base,
              history: async (fromSeq, toSeq, signal) => {
                await historyGate?.promise;
                return base.history(fromSeq, toSeq, signal);
              },
            }),
          });
          return room;
        }}
      />
    ),
    root,
  );
}
