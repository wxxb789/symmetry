import type { JSX } from "@solidjs/web";
import { createEffect, createMemo, For, onSettled, Show, untrack } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import type { HistoryDirection, LiveWorkroom } from "../lib/live-workroom.ts";
import type { RoomCommands } from "../lib/room-commands.ts";
import { createVirtualList, type VirtualList } from "../lib/virtualizer.ts";
import type { WorkroomView } from "../lib/workroom-store.ts";
import { Icon } from "../shell/icons.tsx";
import { estimateRowSize, isCompactRowModel, RowBody, type UserNameLookup } from "./rows.tsx";

const EDGE_ROWS = 40;
/** `--space-2xl` above the first row. */
const LIST_PADDING_TOP = 32;

/** Saved reading position: the event under the viewport's top edge and the distance scrolled into it. */
interface ReadingAnchor {
  readonly seq: number;
  readonly delta: number;
}

function parseAnchor(value: string | null): ReadingAnchor | null {
  const match = value === null ? null : /^(\d+):(-?\d+(?:\.\d+)?)$/.exec(value);
  return match === null ? null : { seq: Number(match[1]), delta: Number(match[2]) };
}

function TimelineRow(props: {
  readonly rowKey: string;
  readonly view: WorkroomView;
  readonly list: VirtualList;
  readonly lens: string;
  readonly userNames?: UserNameLookup;
  readonly streamProfile?: string | null;
  readonly commands: RoomCommands;
}): JSX.Element {
  const key = untrack(() => props.rowKey);
  const model = createMemo(() => props.view.row(key), { name: `row:${key}` });
  const redactPending = createMemo(() => {
    const row = model();
    if (row?.kind !== "event") return false;
    return props.commands.redaction(row.seq)?.status === "pending";
  });
  const streamText = (): string | undefined => {
    const row = model();
    return row?.kind === "stream" ? props.view.streamText[row.turnKey] : undefined;
  };
  let rowElement: HTMLDivElement | undefined;
  let contentElement: HTMLDivElement | undefined;
  onSettled(() => (rowElement === undefined || contentElement === undefined ? undefined : props.list.observeRow(rowElement, contentElement, key)));
  return (
    <div ref={rowElement} data-row-key={key}>
      <div
        ref={contentElement}
        class={["mx-auto w-full max-w-[calc(var(--reading-measure)+48px)] px-xl", isCompactRowModel(model()) ? "pb-md" : "pb-2xl"]}
      >
        <Show when={model()}>
          {(current) => (
            <RowBody
              model={current()}
              streamText={streamText()}
              rowKey={key}
              lens={props.lens}
              {...(props.userNames === undefined ? {} : { userNames: props.userNames })}
              {...(props.streamProfile === undefined ? {} : { streamProfile: props.streamProfile })}
              onRedact={props.commands.redactEvent}
              redactPending={redactPending()}
            />
          )}
        </Show>
      </div>
    </div>
  );
}

export function Timeline(props: {
  readonly room: LiveWorkroom;
  readonly scrollKey: string;
  readonly lens: string;
  readonly userNames?: UserNameLookup;
  readonly streamProfile?: string | null;
}): JSX.Element {
  const room = untrack(() => props.room);
  const view = room.view;
  const preferenceKey = `scroll:${untrack(() => props.scrollKey)}`;
  const requests = new AbortController();
  /** A scroll target waiting for its window: the live tail after a jump, or the saved reading position. */
  let target: ReadingAnchor | "end" | null = parseAnchor(readPreference(preferenceKey));
  let restoring: "idle" | "loading" | "done" = "idle";
  /** The restored row until the list reports it under the top edge; ranges reported before that are stale. */
  let settling: string | null = null;
  let settleTimer: number | undefined;
  let loading = false;
  let persistTimer: number | undefined;
  /** Debounced reading position not yet written (undefined: nothing pending). */
  let unsaved: string | null | undefined;

  const load = (direction: HistoryDirection): Promise<boolean> => {
    loading = true;
    return room.page(direction, requests.signal).finally(() => {
      loading = false;
    });
  };

  const visibleKeys = createMemo(() => {
    const all = view.keys();
    if (props.lens !== "skim") return all;
    return all.filter((k) => {
      const row = view.peek(k);
      if (row === undefined || row.kind !== "event") return true;
      return (
        row.event.kind === "message" ||
        row.event.kind === "held_draft" ||
        row.event.kind === "switch_receipt" ||
        row.event.kind === "approval_state" ||
        row.event.kind === "driver_changed" ||
        row.event.kind === "relay_state"
      );
    });
  });

  const list = createVirtualList({
    keys: visibleKeys,
    estimateSize: (key) => estimateRowSize(view.peek(key)),
    paddingStart: LIST_PADDING_TOP,
    onRange: (range) => {
      if (settling !== null) {
        if (range.anchor?.key !== settling) return;
        settling = null;
      }
      if (target === null) room.followTail(range.atEnd);
      if (target === null) {
        const anchor = range.anchor;
        const row = anchor === null ? undefined : view.peek(anchor.key);
        const position =
          range.atEnd ? null : anchor !== null && (row?.kind === "event" || row?.kind === "tombstone") ? `${String(row.seq)}:${String(anchor.delta)}` : undefined;
        if (position !== undefined) {
          unsaved = position;
          window.clearTimeout(persistTimer);
          persistTimer = window.setTimeout(() => {
            if (unsaved !== undefined) writePreference(preferenceKey, unsaved);
            unsaved = undefined;
          }, 250);
        }
      }
      if (loading || target !== null) return;
      const { entries, hasNewer } = view.peekWindow();
      if (range.startIndex < EDGE_ROWS && (entries[0]?.seq ?? 1) > 1) void load("older");
      else if (range.endIndex > range.count - EDGE_ROWS && hasNewer) void load("newer");
    },
  });

  createEffect(
    () => view.keys(),
    () => {
      const pending = target;
      const { entries, hasNewer } = view.peekWindow();
      if (pending === null || entries.length === 0) return;
      if (pending === "end") {
        if (hasNewer) return;
        target = null;
        list.scrollToEnd();
        return;
      }
      const entry = entries.find((candidate) => candidate.seq === pending.seq);
      if (entry !== undefined) {
        target = null;
        settling = entry.key;
        window.clearTimeout(settleTimer);
        // A position the list cannot reach (clamped at an edge) stops holding paging back.
        settleTimer = window.setTimeout(() => {
          settling = null;
        }, 1000);
        list.scrollToKey(entry.key, pending.delta);
        return;
      }
      if (restoring === "loading") return;
      // Only an older position is fetched (once); anything else is gone and the tail stays.
      if (restoring === "done" || pending.seq >= (entries[0]?.seq ?? 1)) {
        target = null;
        return;
      }
      restoring = "loading";
      void load({ around: pending.seq }).then((applied) => {
        restoring = "done";
        if (!applied) target = null;
      });
    },
  );

  const jumpToLatest = (): void => {
    if (!view.peekWindow().hasNewer) {
      list.scrollToEnd();
      return;
    }
    target = "end";
    void load("tail").then((applied) => {
      if (!applied && target === "end") target = null;
    });
  };

  onSettled(() => () => {
    requests.abort();
    window.clearTimeout(persistTimer);
    window.clearTimeout(settleTimer);
    if (unsaved !== undefined) writePreference(preferenceKey, unsaved);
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
          <div class="absolute inset-x-0 top-0" style={{ transform: `translateY(${String(list.offsetTop())}px)` }}>
            <For each={list.visibleKeys()}>
              {(key) => (
                <TimelineRow
                  rowKey={key}
                  view={view}
                  list={list}
                  lens={props.lens}
                  {...(props.userNames === undefined ? {} : { userNames: props.userNames })}
                  {...(props.streamProfile === undefined ? {} : { streamProfile: props.streamProfile })}
                  commands={room.commands}
                />
              )}
            </For>
          </div>
        </div>
      </div>
      <Show when={!list.atEnd()}>
        <button
          type="button"
          class="frosted-md absolute bottom-md left-1/2 inline-flex min-h-9 -translate-x-1/2 items-center gap-xs rounded-full bg-surface-float/90 px-md text-label-sm text-on-surface milled-bevel dual-shadow hover:text-primary"
          onClick={jumpToLatest}
        >
          <Icon name="arrowDown" size={14} />
          Jump to latest
        </button>
      </Show>
    </div>
  );
}
