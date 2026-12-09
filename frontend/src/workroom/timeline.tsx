// Virtualized Workroom timeline over the byte-bounded event window.
//
// Paging: when the rendered range nears the window's start (or end, while newer
// events exist beyond it) the next history slice is fetched and merged through the
// reducer, which evicts the far side to stay within 600 events / 8 MB. The
// virtualizer's `anchorTo: "end"` keeps the reading position across the prepend.
// Follow mode: pinned within 24 px of the end, new rows and tail growth follow;
// scrolled up, nothing moves and a "Jump to latest" pill appears.
import type { JSX } from "@solidjs/web";
import { createMemo, For, onSettled, Show, untrack } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import { createVirtualList, type VirtualList } from "../lib/virtualizer.ts";
import type { WorkroomView } from "../lib/workroom-store.ts";
import { Icon } from "../shell/icons.tsx";
import { estimateRowSize, RowBody } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";

const PAGE_SIZE = 100;
const EDGE_ROWS = 40;

function TimelineRow(props: { readonly rowKey: string; readonly view: WorkroomView; readonly list: VirtualList }): JSX.Element {
  // A row's key is its identity: the keyed <For> remounts a row rather than re-keying it.
  const key = untrack(() => props.rowKey);
  const model = createMemo(() => props.view.row(key), { name: `row:${key}` });
  const streamText = (): string | undefined => {
    const row = model();
    return row?.kind === "stream" ? props.view.streamText[row.turnKey] : undefined;
  };
  let element: HTMLDivElement | undefined;
  onSettled(() => (element === undefined ? undefined : props.list.observeRow(element, key)));
  return (
    <div ref={element} class="mx-auto w-full max-w-[calc(var(--reading-measure)+48px)] px-xl pb-2xl" data-row-key={key}>
      <Show when={model()}>{(row) => <RowBody model={row()} streamText={streamText()} rowKey={key} />}</Show>
    </div>
  );
}

export function Timeline(props: { readonly source: WorkroomSource; readonly scrollKey: string; readonly lens: string }): JSX.Element {
  const source = untrack(() => props.source);
  const scrollKey = untrack(() => props.scrollKey);
  const view = source.view;
  const savedOffset = Number(readPreference(`scroll:${scrollKey}`));
  let loading = false;
  let persistTimer: number | undefined;

  const loadPage = async (direction: "older" | "newer"): Promise<void> => {
    const entries = source.channel.entries;
    const first = entries[0];
    const last = entries.at(-1);
    if (first === undefined || last === undefined) return;
    loading = true;
    try {
      if (direction === "older") {
        const frames = await source.history(Math.max(1, first.seq - PAGE_SIZE), first.seq - 1);
        source.channel.prependHistory(frames);
      } else {
        const frames = await source.history(last.seq + 1, last.seq + PAGE_SIZE);
        source.channel.appendHistory(frames);
      }
      view.sync();
    } finally {
      loading = false;
    }
  };

  const list = createVirtualList({
    keys: view.keys,
    estimateSize: (key) => estimateRowSize(view.peek(key)),
    ...(Number.isFinite(savedOffset) && savedOffset > 0 ? { initialOffset: savedOffset } : {}),
    onRange: (range) => {
      source.channel.setFollowTail(range.atEnd);
      window.clearTimeout(persistTimer);
      persistTimer = window.setTimeout(() => writePreference(`scroll:${scrollKey}`, range.atEnd ? null : String(Math.round(range.offset))), 250);
      if (loading) return;
      if (range.startIndex < EDGE_ROWS && (source.channel.entries[0]?.seq ?? 1) > 1) void loadPage("older");
      else if (range.endIndex > range.count - EDGE_ROWS && source.channel.hasNewer) void loadPage("newer");
    },
  });

  return (
    <div class="relative min-h-0 flex-1">
      <div
        ref={list.scrollRef}
        class="h-full overflow-y-auto overscroll-contain [overflow-anchor:none]"
        role="log"
        aria-label="Workroom timeline"
        aria-live="off"
        tabindex="0"
        data-lens={props.lens}
      >
        <div class="relative w-full" style={{ height: `${String(list.totalSize())}px` }}>
          <div class="absolute inset-x-0 top-0 pt-2xl" style={{ transform: `translateY(${String(list.offsetTop())}px)` }}>
            <For each={list.visibleKeys()}>{(key) => <TimelineRow rowKey={key} view={view} list={list} />}</For>
          </div>
        </div>
      </div>
      <Show when={!list.atEnd()}>
        <button
          type="button"
          class="frosted-md absolute bottom-md left-1/2 inline-flex min-h-9 -translate-x-1/2 items-center gap-xs rounded-full bg-surface-float/90 px-md text-label-sm text-on-surface milled-bevel dual-shadow hover:text-primary"
          onClick={() => {
            if (source.channel.hasNewer) {
              source.channel.connect();
              return;
            }
            list.scrollToEnd();
          }}
        >
          <Icon name="arrowDown" size={14} />
          Jump to latest
        </button>
      </Show>
    </div>
  );
}
