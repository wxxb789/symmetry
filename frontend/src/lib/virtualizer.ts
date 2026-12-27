import {
  Virtualizer,
  elementScroll,
  observeElementOffset,
  observeElementRect,
  type VirtualizerOptions,
} from "@tanstack/virtual-core";
import { createEffect, createSignal, onSettled, type Accessor } from "solid-js";

/** Upper bound of the measured-height map (frontend-solid2-ui-dx.md §4.2.1). */
export const HEIGHT_MAP_CAP = 10_000;
/** Distance from the end (px) inside which the list counts as pinned to the tail. */
export const TAIL_REANCHOR_PX = 24;
/** How long a restored reading position is held while the rows around it are measured. */
const RESTORE_HOLD_MS = 1000;
/** Inputs that hand scrolling back to the user immediately. */
const USER_SCROLL_INPUTS = ["wheel", "touchstart", "keydown", "pointerdown"] as const;

export interface VirtualListOptions {
  /** Ordered, unique row keys (persistent: an event's id). */
  readonly keys: Accessor<readonly string[]>;
  /** Deterministic size estimate for a row that has not been measured. */
  readonly estimateSize: (key: string) => number;
  readonly overscan?: number;
  /** Space above the first row, in the virtual coordinates (so offsets match what the reader sees). */
  readonly paddingStart?: number;
  /** Fires (outside any reactive scope) after the core reports a change. */
  readonly onRange?: (range: VisibleRange) => void;
}

export interface VisibleRange {
  readonly startIndex: number;
  readonly endIndex: number;
  readonly count: number;
  readonly atEnd: boolean;
  /** The row under the viewport's top edge and the scroll distance into it (a stable reading position). */
  readonly anchor: { readonly key: string; readonly delta: number } | null;
}

export interface VirtualList {
  readonly instance: Virtualizer<HTMLElement, HTMLElement>;
  readonly visibleKeys: Accessor<readonly string[]>;
  readonly offsetTop: Accessor<number>;
  readonly totalSize: Accessor<number>;
  readonly atEnd: Accessor<boolean>;
  /** Ref for the scrolling element. */
  readonly scrollRef: (el: HTMLElement) => void;
  /**
   * Starts measuring a mounted row through its `content` element; returns the function that stops it.
   * The row is sized to the content height rounded up to a whole pixel, so every row start is an integer
   * and a whole-pixel scroll position can hold an anchor exactly (0 px drift).
   */
  readonly observeRow: (row: HTMLElement, content: HTMLElement, key: string) => () => void;
  readonly scrollToEnd: () => void;
  /** Puts `delta` px of row `key` above the viewport's top edge, as soon as the key is in the list. */
  readonly scrollToKey: (key: string, delta: number) => void;
}

const sameKeys = (a: readonly string[], b: readonly string[]): boolean =>
  a.length === b.length && a.every((key, i) => key === b[i]);

export function createVirtualList(options: VirtualListOptions): VirtualList {
  let scrollElement: HTMLElement | null = null;
  let keys: readonly string[] = [];
  let keyIndex = new Map<string, number>();
  let published: readonly string[] = [];
  /** Observed content element → its row element and key. */
  const mounted = new Map<Element, { readonly row: HTMLElement; readonly key: string }>();
  /** A reading position waiting for its key to reach the list (keys and targets can update in either order). */
  let pendingTarget: { readonly key: string; readonly delta: number } | null = null;
  /**
   * A reading position being held while rows around it replace their estimates with measurements:
   * re-targeted each frame until it holds, the user scrolls, or RESTORE_HOLD_MS passes.
   */
  let holding: { readonly key: string; readonly delta: number; readonly until: number } | null = null;
  let holdFrame = 0;
  /** Last published top-row reading anchor, used to preserve position when viewport/content resize in the same frame. */
  let lastAnchor: { readonly key: string; readonly delta: number } | null = null;

  const [visibleKeys, setVisibleKeys] = createSignal<readonly string[]>([]);
  const [offsetTop, setOffsetTop] = createSignal(0);
  const [totalSize, setTotalSize] = createSignal(0);
  const [atEnd, setAtEnd] = createSignal(true);
  let inResize = false;

  const base: VirtualizerOptions<HTMLElement, HTMLElement> = {
    count: 0,
    getScrollElement: () => scrollElement,
    getItemKey: (index) => keys[index] ?? index,
    estimateSize: (index) => {
      const key = keys[index];
      return key === undefined ? 64 : options.estimateSize(key);
    },
    scrollToFn: elementScroll,
    observeElementRect,
    observeElementOffset,
    overscan: options.overscan ?? 6,
    paddingStart: options.paddingStart ?? 0,
    anchorTo: "end",
    followOnAppend: true,
    scrollEndThreshold: TAIL_REANCHOR_PX,
    onChange: (instance) => publish(instance),
  };
  const instance = new Virtualizer<HTMLElement, HTMLElement>(base);

  function publish(v: Virtualizer<HTMLElement, HTMLElement>): void {
    const items = v.getVirtualItems();
    const next = items.map((item) => String(item.key));
    if (!sameKeys(next, published)) {
      published = next;
      setVisibleKeys(next);
    }
    setOffsetTop(items[0]?.start ?? 0);
    setTotalSize(v.getTotalSize());
    const end = v.isAtEnd();
    setAtEnd(end);
    const first = items[0];
    const last = items.at(-1);
    if (options.onRange !== undefined && first !== undefined && last !== undefined) {
      const offset = v.scrollOffset ?? 0;
      const top = v.getVirtualItemForOffset(offset);
      const anchor = top === undefined ? null : { key: String(top.key), delta: offset - top.start };
      if (!inResize && holding === null) {
        if (!end && anchor !== null) lastAnchor = anchor;
        else if (end) lastAnchor = null;
      }
      options.onRange({ startIndex: first.index, endIndex: last.index, count: keys.length, atEnd: end, anchor });
    } else if (!inResize && holding === null && !end) {
      const offset = v.scrollOffset ?? 0;
      const top = v.getVirtualItemForOffset(offset);
      lastAnchor = top === undefined ? null : { key: String(top.key), delta: offset - top.start };
    } else if (!inResize && holding === null) {
      lastAnchor = null;
    }
  }

  function capHeightMap(): void {
    const cache = instance.itemSizeCache;
    if (cache.size <= HEIGHT_MAP_CAP) return;
    const live = new Set(published);
    for (const key of cache.keys()) {
      if (cache.size <= HEIGHT_MAP_CAP) break;
      if (!live.has(String(key))) cache.delete(key);
    }
  }

  function applyTarget(): void {
    if (pendingTarget === null || !keyIndex.has(pendingTarget.key)) return;
    holding = { ...pendingTarget, until: performance.now() + RESTORE_HOLD_MS };
    pendingTarget = null;
    hold();
  }

  function hold(): void {
    holdFrame = 0;
    const index = holding === null || performance.now() > holding.until ? undefined : keyIndex.get(holding.key);
    const start = index === undefined ? undefined : instance.getOffsetForIndex(index, "start")?.[0];
    if (holding === null || start === undefined) {
      holding = null;
      return;
    }
    const goal = start + holding.delta;
    if (Math.abs((instance.scrollOffset ?? 0) - goal) > 0.5) instance.scrollToOffset(goal);
    holdFrame = requestAnimationFrame(hold);
  }

  function releaseHold(): void {
    holding = null;
    cancelAnimationFrame(holdFrame);
  }

  const resizeObserver = new ResizeObserver((entries) => {
    if (scrollElement !== null) {
      const width = scrollElement.clientWidth;
      if (viewportWidth >= 0 && width !== viewportWidth) {
        viewportWidth = width;
        invalidateOffscreen();
      }
    }
    for (const entry of entries) {
      const row = mounted.get(entry.target);
      const index = row === undefined ? undefined : keyIndex.get(row.key);
      const content = entry.borderBoxSize[0]?.blockSize;
      if (row === undefined || index === undefined || content === undefined || content <= 0) continue;
      const size = Math.ceil(content);
      const height = `${String(size)}px`;
      if (row.row.style.height !== height) row.row.style.height = height;
      instance.resizeItem(index, size);
    }
    capHeightMap();
  });

  /**
   * Width, font or density changed: measured heights of rows that are not mounted are stale. Window rows
   * fall back to their estimate and mounted rows re-measure through their own observer. The sizes are
   * dropped in one pass and the layout rebuilt once (a fresh `getItemKey` identity invalidates the core's
   * measurement memo); the row under the top edge is held in place while the new sizes settle.
   */
  function invalidateOffscreen(): void {
    const saved = instance.isAtEnd() ? null : lastAnchor;
    const live = new Set([...mounted.values()].map((row) => row.key));
    const cache = instance.itemSizeCache;
    const before = cache.size;
    for (const key of cache.keys()) if (!live.has(String(key))) cache.delete(key);
    if (cache.size === before) {
      if (saved !== null) {
        pendingTarget = saved;
        applyTarget();
      }
      return;
    }
    inResize = true;
    instance.setOptions({ ...base, count: keys.length, getItemKey: (index) => keys[index] ?? index });
    instance._willUpdate();
    publish(instance);
    inResize = false;
    if (saved !== null) {
      pendingTarget = saved;
      applyTarget();
    }
  }

  let viewportWidth = -1;
  const viewportObserver = new ResizeObserver((entries) => {
    const width = entries[0]?.contentRect.width ?? viewportWidth;
    if (viewportWidth >= 0 && width !== viewportWidth) {
      viewportWidth = width;
      invalidateOffscreen();
    } else {
      viewportWidth = width;
    }
  });
  const densityObserver = new MutationObserver(invalidateOffscreen);

  createEffect(
    () => options.keys(),
    (next) => {
      keys = next;
      keyIndex = new Map(next.map((key, index) => [key, index]));
      instance.setOptions({ ...base, count: next.length });
      instance._willUpdate();
      publish(instance);
      applyTarget();
    },
  );

  onSettled(() => {
    const cleanup = instance._didMount();
    instance._willUpdate();
    publish(instance);
    if (scrollElement !== null) viewportObserver.observe(scrollElement);
    for (const input of USER_SCROLL_INPUTS) scrollElement?.addEventListener(input, releaseHold, { passive: true });
    // Dynamic text size and theme density are root attributes; web fonts swap metrics on load.
    densityObserver.observe(document.documentElement, { attributes: true, attributeFilter: ["style", "data-density"] });
    document.fonts.addEventListener("loadingdone", invalidateOffscreen);
    return () => {
      cleanup();
      releaseHold();
      for (const input of USER_SCROLL_INPUTS) scrollElement?.removeEventListener(input, releaseHold);
      resizeObserver.disconnect();
      viewportObserver.disconnect();
      densityObserver.disconnect();
      document.fonts.removeEventListener("loadingdone", invalidateOffscreen);
    };
  });

  return {
    instance,
    visibleKeys,
    offsetTop,
    totalSize,
    atEnd,
    scrollRef: (el) => {
      scrollElement = el;
    },
    observeRow: (row, content, key) => {
      mounted.set(content, { row, key });
      resizeObserver.observe(content);
      return () => {
        mounted.delete(content);
        resizeObserver.unobserve(content);
      };
    },
    scrollToEnd: () => {
      releaseHold();
      instance.scrollToEnd({
        onSettled: (reached) => {
          // Sizer commits can change isAtEnd without changing the reported item range.
          if (reached && instance.scrollElement !== null) publish(instance);
        },
      });
    },
    scrollToKey: (key, delta) => {
      pendingTarget = { key, delta };
      applyTarget();
    },
  };
}
