import type { JSX } from "@solidjs/web";
import { createEffect, createMemo, For, onSettled, Show, untrack } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import { createVirtualList, type VirtualList } from "../lib/virtualizer.ts";
import type { WorkroomView } from "../lib/workroom-store.ts";
import { Icon } from "../shell/icons.tsx";
import { estimateRowSize, isCompactRowModel, RowBody, type UserNameLookup } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";

const PAGE_SIZE = 100;
const EDGE_ROWS = 40;
const PAGE_ATTEMPTS = 3;
/** `--space-2xl` above the first row. */
const LIST_PADDING_TOP = 32;

export type HistoryRequest =
  | { readonly kind: "older" }
  | { readonly kind: "newer" }
  | { readonly kind: "tail" }
  | { readonly kind: "around"; readonly seq: number };

/**
 * Fetches and applies one history page. A newer redaction version triggers snapshot replacement
 * instead of paging; a tail jump that raced new live events is repeated.
 */
export async function loadHistory(source: WorkroomSource, request: HistoryRequest, signal: AbortSignal): Promise<boolean> {
  const channel = source.channel;
  for (let attempt = 0; attempt < PAGE_ATTEMPTS; attempt += 1) {
    const first = channel.entries[0]?.seq ?? 1;
    const last = channel.entries.at(-1)?.seq ?? 0;
    const live = channel.roomSeq;
    const [from, to] =
      request.kind === "older"
        ? [Math.max(1, first - PAGE_SIZE), first - 1]
        : request.kind === "newer"
          ? [last + 1, last + PAGE_SIZE]
          : request.kind === "tail"
            ? [Math.max(1, live - PAGE_SIZE + 1), live]
            : [Math.max(1, request.seq - PAGE_SIZE), Math.min(live, request.seq + PAGE_SIZE)];
    if (to < from) return false;
    const page = await source.history(from, to, signal);
    if (signal.aborted || page === null) return false;
    const applied =
      request.kind === "older"
        ? channel.prependHistory(page)
        : request.kind === "newer"
          ? channel.appendHistory(page)
          : channel.replaceWindow(page);
    source.view.sync();
    if (applied && request.kind === "tail" && channel.hasNewer) continue;
    return applied;
  }
  return false;
}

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
  readonly onRedact?: (seq: number) => void;
  readonly pendingRedactions: ReadonlySet<number>;
}): JSX.Element {
  const key = untrack(() => props.rowKey);
  const model = createMemo(() => props.view.row(key), { name: `row:${key}` });
  const redactPending = createMemo(() => {
    const row = model();
    if (row?.kind !== "event") return false;
    return props.pendingRedactions.has(row.seq);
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
              {...(props.onRedact === undefined ? {} : { onRedact: props.onRedact })}
              redactPending={redactPending()}
            />
          )}
        </Show>
      </div>
    </div>
  );
}

export function Timeline(props: {
  readonly source: WorkroomSource;
  readonly scrollKey: string;
  readonly lens: string;
  readonly userNames?: UserNameLookup;
  readonly streamProfile?: string | null;
}): JSX.Element {
  const source = untrack(() => props.source);
  const channel = source.channel;
  const view = source.view;
  const preferenceKey = `scroll:${untrack(() => props.scrollKey)}`;
  const requests = new AbortController();
  const pendingRedactions = createMemo(() => {
    const sequences = new Set<number>();
    for (const command of view.commands()) {
      if (command.kind !== "redact_event" || command.status !== "pending") continue;
      const seq = command.payload["seq"];
      if (typeof seq === "number") sequences.add(seq);
    }
    return sequences;
  });
  const onRedact = (seq: number): void => {
    source.send("redact_event", { seq });
  };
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

  const load = (request: HistoryRequest): Promise<boolean> => {
    loading = true;
    return loadHistory(source, request, requests.signal).finally(() => {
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
      if (target === null) channel.setFollowTail(range.atEnd);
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
      if (range.startIndex < EDGE_ROWS && (channel.entries[0]?.seq ?? 1) > 1) void load({ kind: "older" });
      else if (range.endIndex > range.count - EDGE_ROWS && channel.hasNewer) void load({ kind: "newer" });
    },
  });

  createEffect(
    () => view.keys(),
    () => {
      const pending = target;
      if (pending === null || channel.entries.length === 0) return;
      if (pending === "end") {
        if (channel.hasNewer) return;
        target = null;
        list.scrollToEnd();
        return;
      }
      const entry = channel.entries.find((candidate) => candidate.seq === pending.seq);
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
      if (restoring === "done" || pending.seq >= (channel.entries[0]?.seq ?? 1)) {
        target = null;
        return;
      }
      restoring = "loading";
      void load({ kind: "around", seq: pending.seq }).then((applied) => {
        restoring = "done";
        if (!applied) target = null;
      });
    },
  );

  const jumpToLatest = (): void => {
    if (!channel.hasNewer) {
      list.scrollToEnd();
      return;
    }
    target = "end";
    void load({ kind: "tail" }).then((applied) => {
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
                  onRedact={onRedact}
                  pendingRedactions={pendingRedactions()}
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
