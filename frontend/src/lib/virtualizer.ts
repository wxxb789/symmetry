// Solid 2 adapter over @tanstack/virtual-core (frontend-solid2-ui-dx.md §4.2.4).
//
// The core owns every scroll decision — `anchorTo: "end"` keeps the reading
// position across history prepends and row growth, `followOnAppend` pins the tail
// while the reader sits within `scrollEndThreshold` of the end. This adapter only
// publishes the core's state into signals and feeds it row sizes; it never writes
// scrollTop itself, so there is a single anchor authority.
//
// Rows render in normal flow inside a wrapper translated to the first rendered
// item's start, so a mounted row reads no per-row layout signal: streaming growth
// of the tail never re-runs another row's bindings (Gate 3). Row sizes come from one
// shared ResizeObserver keyed by row key, which also covers container width
// changes and web-font swaps (each re-measures every mounted row).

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

export interface VirtualListOptions {
  /** Ordered, unique row keys (persistent: an event's id). */
  readonly keys: Accessor<readonly string[]>;
  /** Deterministic size estimate for a row that has not been measured. */
  readonly estimateSize: (key: string) => number;
  readonly overscan?: number;
  readonly initialOffset?: number;
  /** Fires (outside any reactive scope) after the core reports a change. */
  readonly onRange?: (range: { startIndex: number; endIndex: number; count: number; atEnd: boolean; offset: number }) => void;
}

export interface VirtualList {
  readonly instance: Virtualizer<HTMLElement, HTMLElement>;
  readonly visibleKeys: Accessor<readonly string[]>;
  readonly offsetTop: Accessor<number>;
  readonly totalSize: Accessor<number>;
  readonly atEnd: Accessor<boolean>;
  /** Ref for the scrolling element. */
  readonly scrollRef: (el: HTMLElement) => void;
  /** Starts measuring a mounted row; returns the function that stops it. */
  readonly observeRow: (el: HTMLElement, key: string) => () => void;
  readonly scrollToEnd: () => void;
}

const sameKeys = (a: readonly string[], b: readonly string[]): boolean =>
  a.length === b.length && a.every((key, i) => key === b[i]);

export function createVirtualList(options: VirtualListOptions): VirtualList {
  let scrollElement: HTMLElement | null = null;
  let keys: readonly string[] = [];
  let keyIndex = new Map<string, number>();
  let published: readonly string[] = [];
  const mounted = new Map<Element, string>();

  const [visibleKeys, setVisibleKeys] = createSignal<readonly string[]>([]);
  const [offsetTop, setOffsetTop] = createSignal(0);
  const [totalSize, setTotalSize] = createSignal(0);
  const [atEnd, setAtEnd] = createSignal(true);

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
    anchorTo: "end",
    followOnAppend: true,
    scrollEndThreshold: TAIL_REANCHOR_PX,
    ...(options.initialOffset === undefined ? {} : { initialOffset: options.initialOffset }),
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
      options.onRange({ startIndex: first.index, endIndex: last.index, count: keys.length, atEnd: end, offset: v.scrollOffset ?? 0 });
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

  const resizeObserver = new ResizeObserver((entries) => {
    for (const entry of entries) {
      const key = mounted.get(entry.target);
      const index = key === undefined ? undefined : keyIndex.get(key);
      const size = entry.borderBoxSize[0]?.blockSize;
      if (index !== undefined && size !== undefined && size > 0) instance.resizeItem(index, size);
    }
    capHeightMap();
  });

  createEffect(
    () => options.keys(),
    (next) => {
      keys = next;
      keyIndex = new Map(next.map((key, index) => [key, index]));
      instance.setOptions({ ...base, count: next.length });
      instance._willUpdate();
      publish(instance);
    },
  );

  onSettled(() => {
    const cleanup = instance._didMount();
    instance._willUpdate();
    publish(instance);
    return () => {
      cleanup();
      resizeObserver.disconnect();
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
    observeRow: (el, key) => {
      mounted.set(el, key);
      resizeObserver.observe(el);
      return () => {
        mounted.delete(el);
        resizeObserver.unobserve(el);
      };
    },
    scrollToEnd: () => instance.scrollToEnd(),
  };
}
