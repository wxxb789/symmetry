import type { JSX } from "@solidjs/web";
import { useSearchParams } from "@solidjs/router";
import { createEffect, createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import { fetchInbox, formatApiError } from "../lib/portal-api.ts";
import { portalPath } from "../lib/portal-path.ts";
import type { InboxItem, InboxResponse } from "../lib/portal-schemas.ts";
import { Segmented } from "../primitives/tabs.tsx";

const FILTERS = [
  { value: "all", label: "All" },
  { value: "attention", label: "Attention" },
  { value: "relays", label: "Relays" },
  { value: "conflicts", label: "Conflicts" },
] as const;
type InboxFilter = (typeof FILTERS)[number]["value"];

const KIND_LABELS: Record<string, string> = {
  pending_approval: "Approval",
  steer_unknown: "Steer unknown",
  held_for_human: "Held for human",
  waiting_for_human_runner: "Waiting for runner",
  incoming_relay: "Incoming relay",
  human_relay_invite: "Relay invite",
  proposed_conflict: "Dreaming conflict",
  thread_reply: "Thread reply",
};

function matchesFilter(item: InboxItem, filter: InboxFilter): boolean {
  if (filter === "all") return true;
  if (filter === "attention") {
    return (
      item.kind === "pending_approval" ||
      item.kind === "steer_unknown" ||
      item.kind === "held_for_human" ||
      item.kind === "waiting_for_human_runner"
    );
  }
  if (filter === "relays") return item.kind === "incoming_relay" || item.kind === "human_relay_invite";
  return item.kind === "proposed_conflict";
}

function relativeTime(iso: string | null): string {
  if (iso === null) return "";
  const ms = Date.now() - Date.parse(iso);
  if (!Number.isFinite(ms) || ms < 60_000) return "now";
  const mins = Math.floor(ms / 60_000);
  if (mins < 60) return `${String(mins)}m`;
  const hrs = Math.floor(mins / 60);
  if (hrs < 24) return `${String(hrs)}h`;
  return `${String(Math.floor(hrs / 24))}d`;
}

/** P3-17: Enforce same-origin `/portal/...` scheme boundary at render time as well as decode time. */
function safeItemHref(item: InboxItem): string {
  const checked = portalPath(item.href);
  if (checked !== null) {
    if (item.kind === "pending_approval" && item.workroom_id !== null && !checked.includes("tab=")) {
      return `/portal/workrooms/${encodeURIComponent(item.workroom_id)}?tab=participants`;
    }
    return checked;
  }
  if (item.workroom_id !== null) return `/portal/workrooms/${encodeURIComponent(item.workroom_id)}`;
  return "/portal/inbox";
}

export interface InboxViewProps {
  readonly data: InboxResponse | null;
  readonly loading: boolean;
  readonly error: string | null;
  readonly onRefresh?: () => void;
}

export function InboxView(props: InboxViewProps): JSX.Element {
  const [search, setSearch] = useSearchParams();
  const filter = (): InboxFilter => {
    const raw = search["filter"];
    return raw === "attention" || raw === "relays" || raw === "conflicts" ? raw : "all";
  };

  // P2-09: Defer scroll restoration until async inbox items are loaded & mounted.
  // Never overwrite saved scrollTop with clamped `0` during subsequent refreshes.
  const inboxScrollKey = "scroll:route:inbox";
  let scrollEl: HTMLDivElement | undefined;
  const readSavedInboxScroll = (): number => {
    const raw = Number(readPreference(inboxScrollKey));
    return Number.isFinite(raw) && raw > 0 ? raw : 0;
  };
  let pendingScrollRestore: number | null = readSavedInboxScroll() || null;
  let userScrolled = false;
  let restoringNow = false;

  createEffect(
    () => [props.loading, props.data !== null] as const,
    ([loading, loaded]) => {
      const target = scrollEl;
      if (loading) {
        const saved = readSavedInboxScroll();
        if (saved > 0) pendingScrollRestore = saved;
        return;
      }
      if (!loaded || pendingScrollRestore === null || target === undefined) return;
      const desired = pendingScrollRestore;
      queueMicrotask(() => {
        if (props.loading || target !== scrollEl) return;
        restoringNow = true;
        target.scrollTop = desired;
        pendingScrollRestore = null;
        queueMicrotask(() => {
          restoringNow = false;
        });
      });
    },
  );
  onSettled(() => {
    return () => {
      if (!props.loading && scrollEl !== undefined && pendingScrollRestore === null && (userScrolled || scrollEl.scrollTop > 0)) {
        writePreference(inboxScrollKey, scrollEl.scrollTop > 0 ? String(Math.round(scrollEl.scrollTop)) : null);
      }
    };
  });

  const filtered = createMemo(() => (props.data?.items ?? []).filter((item) => matchesFilter(item, filter())));

  return (
    <main class="flex min-w-0 flex-1 flex-col bg-canvas">
      <header class="frosted-md flex min-h-[52px] items-center justify-between gap-lg border-b border-hairline bg-surface/80 px-xl">
        <div class="flex items-center gap-sm">
          <span class="font-mono text-mono-sm text-ink-secondary">symmetry</span>
          <span class="text-ink-muted" aria-hidden="true">/</span>
          <h1 class="text-title-md text-on-surface">Inbox</h1>
          <Show when={props.data}>
            {(inbox) => (
              <span class="rounded-xs bg-surface-float px-sm py-xs font-mono text-mono-xs tabular-nums text-ink-secondary milled-bevel">
                {String(inbox().counts.total)}
              </span>
            )}
          </Show>
        </div>
        <div class="flex items-center gap-sm">
          <Segmented
            label="Inbox filter"
            items={FILTERS}
            value={filter()}
            onChange={(next) => setSearch({ filter: next === "all" ? undefined : next })}
          />
          <Show when={props.onRefresh}>
            {(refresh) => (
              <button
                type="button"
                class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary"
                onClick={() => refresh()()}
              >
                Refresh
              </button>
            )}
          </Show>
        </div>
      </header>

      <div
        ref={scrollEl}
        class="min-h-0 flex-1 overflow-y-auto px-xl py-xl"
        onScroll={(e) => {
          if (props.loading || restoringNow) return;
          const top = Math.round(e.currentTarget.scrollTop);
          if (pendingScrollRestore !== null && top < pendingScrollRestore) return;
          pendingScrollRestore = null;
          userScrolled = true;
          writePreference(inboxScrollKey, top > 0 ? String(top) : null);
        }}
      >
        <div class="mx-auto flex w-full max-w-[920px] flex-col gap-lg">
          <Show when={props.data}>
            {(inbox) => (
              <div class="grid grid-cols-2 gap-sm sm:grid-cols-4">
                <div class="rounded bg-surface p-md milled-bevel">
                  <p class="text-label-xs uppercase text-ink-secondary">Approvals</p>
                  <p class="mt-xs font-mono text-title-md tabular-nums text-amber-ink">{String(inbox().counts.approvals)}</p>
                </div>
                <div class="rounded bg-surface p-md milled-bevel">
                  <p class="text-label-xs uppercase text-ink-secondary">Attention</p>
                  <p class="mt-xs font-mono text-title-md tabular-nums text-on-surface">{String(inbox().counts.attention)}</p>
                </div>
                <div class="rounded bg-surface p-md milled-bevel">
                  <p class="text-label-xs uppercase text-ink-secondary">Relays</p>
                  <p class="mt-xs font-mono text-title-md tabular-nums text-primary">{String(inbox().counts.relays)}</p>
                </div>
                <div class="rounded bg-surface p-md milled-bevel">
                  <p class="text-label-xs uppercase text-ink-secondary">Dreaming Conflicts</p>
                  <p class="mt-xs font-mono text-title-md tabular-nums text-rose">{String(inbox().counts.conflicts)}</p>
                </div>
              </div>
            )}
          </Show>

          <Show when={props.error}>
            {(msg) => (
              <p role="alert" class="rounded bg-rose-tint p-md text-body-sm text-rose milled-bevel">
                {msg()}
              </p>
            )}
          </Show>

          <Show
            when={!props.loading}
            fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading inbox…</p>}
          >
            <div class="overflow-hidden rounded bg-surface milled-bevel dual-shadow">
              <Show
                when={filtered().length > 0}
                fallback={
                  <div class="p-xl text-center">
                    <p class="text-title-sm text-on-surface">All clear</p>
                    <p class="mt-xs text-body-sm text-ink-secondary">
                      No pending approvals, held runs, relays, or Dreaming conflicts match this filter.
                    </p>
                  </div>
                }
              >
                <ul class="divide-y divide-hairline">
                  <For each={filtered()}>
                    {(item) => (
                      <li>
                        <a
                          href={safeItemHref(item)}
                          class="flex min-h-14 items-center justify-between gap-md px-lg py-md transition-colors duration-spring ease-spring hover:bg-code-well"
                        >
                          <div class="flex min-w-0 items-start gap-sm">
                            <span
                              class={[
                                "mt-1.5 size-1.5 shrink-0 rounded-full",
                                item.severity === "attention" ? "bg-amber jewel-amber" : "bg-primary jewel-sapphire",
                              ]}
                              aria-hidden="true"
                            />
                            <div class="min-w-0">
                              <div class="flex flex-wrap items-baseline gap-sm">
                                <span class="text-label-md font-medium text-on-surface">{item.title}</span>
                                <span class="rounded-xs bg-code-well px-xs py-0.5 font-mono text-mono-xs text-ink-secondary">
                                  {KIND_LABELS[item.kind] ?? item.kind}
                                </span>
                                <Show when={item.kind === "pending_approval"}>
                                  <span class="font-mono text-mono-xs text-primary">
                                    {item.can_act === true ? "Review & Decide →" : "Open room (driver required)"}
                                  </span>
                                </Show>
                              </div>
                              <p class="mt-xs truncate text-body-sm text-ink-secondary">{item.detail}</p>
                            </div>
                          </div>
                          <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
                            {relativeTime(item.occurred_at)}
                          </span>
                        </a>
                      </li>
                    )}
                  </For>
                </ul>
              </Show>
            </div>
          </Show>
        </div>
      </div>
    </main>
  );
}

export default function InboxPage(): JSX.Element {
  const [data, setData] = createSignal<InboxResponse | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);

  const load = (signal?: AbortSignal): void => {
    setLoading(true);
    setError(null);
    void fetchInbox(signal).then((res) => {
      if (signal?.aborted) return;
      setLoading(false);
      if (res.ok) setData(res.data);
      else setError(formatApiError(res.error, "Failed to load inbox"));
    });
  };

  onSettled(() => {
    const controller = new AbortController();
    load(controller.signal);
    return () => controller.abort();
  });

  return <InboxView data={data()} loading={loading()} error={error()} onRefresh={() => load()} />;
}
