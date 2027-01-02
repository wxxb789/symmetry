import type { JSX } from "@solidjs/web";
import { createEffect, createSignal, For, Show, untrack } from "solid-js";
import type { MemoryNote, MemoryRevision } from "../lib/contract.ts";
import { Markdown } from "../lib/safe-markdown.tsx";
import { Popover, PopoverSurface, PopoverTrigger, createPopoverController } from "../primitives/popover.tsx";
import { Icon } from "../shell/icons.tsx";

export interface EditNotePayload {
  readonly title: string;
  readonly summary_line: string;
  readonly body_markdown: string;
  readonly base_revision_id?: string;
  readonly expected_lock_version?: number;
}

export interface LoadedRevisionsPage {
  readonly revisions: readonly MemoryRevision[];
  readonly hasMore: boolean;
  readonly nextCursor: string | null;
}

export interface DreamingMemoryViewProps {
  readonly notes: readonly MemoryNote[];
  readonly loading: boolean;
  readonly selectedNoteId: string | null;
  readonly statusMessage: string | null;
  readonly errorMessage?: string | null;
  readonly hasMore?: boolean;
  /** Monotonic epoch bumped on quarantine to synchronously purge/abort cached & in-flight revision histories (P1-04). */
  readonly cacheInvalidationEpoch?: number;
  /** Authoritative revision IDs redacted by the latest quarantine receipt (P1-04). */
  readonly redactedRevisionIds?: ReadonlySet<string>;
  readonly onLoadMore?: () => void;
  readonly onOpenCitation: (sessionId: string, incarnation: number, turnSeq: number) => void;
  readonly onPin: (note: MemoryNote, pinned: boolean) => Promise<boolean> | boolean | undefined;
  readonly onApprove: (note: MemoryNote, revision: MemoryRevision) => Promise<boolean> | boolean | undefined;
  readonly onReject: (note: MemoryNote, revision: MemoryRevision) => Promise<boolean> | boolean | undefined;
  readonly onEdit: (noteId: string, payload: EditNotePayload) => Promise<boolean> | boolean | undefined;
  readonly onSupersede: (note: MemoryNote, byNoteId: string) => Promise<boolean> | boolean | undefined;
  readonly onLoadRevisions?: (noteId: string, cursor?: string | null) => Promise<LoadedRevisionsPage | null>;
}

export function DreamingMemoryView(props: DreamingMemoryViewProps): JSX.Element {
  const [editingNoteId, setEditingNoteId] = createSignal<string | null>(null);
  const [editBaseRevisionId, setEditBaseRevisionId] = createSignal<string | undefined>(undefined);
  const [editExpectedVersion, setEditExpectedVersion] = createSignal<number | undefined>(undefined);
  const [editTitle, setEditTitle] = createSignal("");
  const [editSummary, setEditSummary] = createSignal("");
  const [editBody, setEditBody] = createSignal("");
  const [editBusy, setEditBusy] = createSignal(false);

  const [supersedeFor, setSupersedeFor] = createSignal<string | null>(null);
  const [supersedeTarget, setSupersedeTarget] = createSignal("");
  const [historyOpen, setHistoryOpen] = createSignal<Record<string, boolean>>({});
  const [menuOpenNoteId, setMenuOpenNoteId] = createSignal<string | null>(null);
  const [loadedRevisions, setLoadedRevisions] = createSignal<Record<string, readonly MemoryRevision[]>>({});
  const [revisionsCursor, setRevisionsCursor] = createSignal<Record<string, string | null>>({});
  const [loadingRevisions, setLoadingRevisions] = createSignal<Record<string, boolean>>({});
  /** P2-08: Tracks expanded revision IDs in paged history so users can inspect body & citations before deciding. */
  const [expandedRevisions, setExpandedRevisions] = createSignal<Record<string, boolean>>({});
  let historyGeneration = 0;
  /** P2-08: Per-note history epoch; a decision bumps it so every older in-flight history read is discarded. */
  const noteHistoryEpochs = new Map<string, number>();

  // P1-04: On quarantine epoch bump, invalidate AND fence every cached or in-flight
  // revision-history fetch synchronously, then refetch fresh history for any open drawers.
  let lastInvalidationEpoch = untrack(() => props.cacheInvalidationEpoch ?? 0);
  createEffect(
    () => [props.cacheInvalidationEpoch ?? 0, props.redactedRevisionIds] as const,
    ([epoch, redactedSet]) => {
      if (redactedSet !== undefined && redactedSet.size > 0) {
        setLoadedRevisions((prev) => {
          const next: Record<string, readonly MemoryRevision[]> = {};
          for (const [noteId, revs] of Object.entries(prev)) {
            next[noteId] = revs.filter((r) => !redactedSet.has(r.revision_id));
          }
          return next;
        });
      }
      if (epoch === lastInvalidationEpoch) return;
      lastInvalidationEpoch = epoch;
      historyGeneration += 1;
      setLoadedRevisions({});
      setRevisionsCursor({});
      setLoadingRevisions({});
      untrack(() => {
        const openIds = Object.entries(historyOpen())
          .filter(([, isOpen]) => isOpen)
          .map(([id]) => id);
        if (props.onLoadRevisions !== undefined) {
          for (const noteId of openIds) {
            void fetchHistoryPage(noteId, null, false);
          }
        }
      });
    },
  );

  const fetchHistoryPage = async (noteId: string, cursor: string | null, append: boolean): Promise<void> => {
    const loader = props.onLoadRevisions;
    if (loader === undefined) return;
    const gen = historyGeneration;
    const noteEpoch = noteHistoryEpochs.get(noteId) ?? 0;
    setLoadingRevisions((prev) => ({ ...prev, [noteId]: true }));
    const page = await loader(noteId, cursor);
    if (gen !== historyGeneration || noteEpoch !== (noteHistoryEpochs.get(noteId) ?? 0)) return;
    setLoadingRevisions((prev) => ({ ...prev, [noteId]: false }));
    if (page === null) return;
    const redacted = props.redactedRevisionIds;
    const safeRevs = redacted === undefined || redacted.size === 0 ? page.revisions : page.revisions.filter((r) => !redacted.has(r.revision_id));
    setLoadedRevisions((prev) => ({
      ...prev,
      [noteId]: append ? [...(prev[noteId] ?? []), ...safeRevs] : safeRevs,
    }));
    setRevisionsCursor((prev) => ({
      ...prev,
      [noteId]: page.hasMore ? page.nextCursor : null,
    }));
  };

  const decideRevision = async (
    note: MemoryNote,
    rev: MemoryRevision,
    action: "approve" | "reject",
  ): Promise<void> => {
    const ok = await Promise.resolve(action === "approve" ? props.onApprove(note, rev) : props.onReject(note, rev));
    if (ok === false) return;
    // P2-08: Fence every older history read for this note (including a first load still in flight),
    // and mark the decided revision non-actionable before refetching, so neither a stale response
    // nor a failed readback can show it as `proposed` again.
    const noteId = note.note_id;
    noteHistoryEpochs.set(noteId, (noteHistoryEpochs.get(noteId) ?? 0) + 1);
    const disposition = action === "approve" ? "approved" : "rejected";
    const cached = loadedRevisions()[noteId];
    if (cached !== undefined) {
      setLoadedRevisions((prev) => ({
        ...prev,
        [noteId]: cached.map((r) => (r.revision_id === rev.revision_id ? { ...r, disposition } : r)),
      }));
    }
    if ((cached !== undefined || historyOpen()[noteId] === true) && props.onLoadRevisions !== undefined) {
      await fetchHistoryPage(noteId, null, false);
    } else {
      setLoadingRevisions((prev) => ({ ...prev, [noteId]: false }));
    }
  };

  const startEdit = (note: MemoryNote): void => {
    const rev = note.current_revision;
    setEditingNoteId(note.note_id);
    setEditBaseRevisionId(rev?.revision_id);
    setEditExpectedVersion(note.lock_version);
    setEditTitle(rev?.title ?? note.slug);
    setEditSummary(rev?.summary_line ?? "");
    setEditBody(rev?.body_markdown ?? "");
  };

  const toggleHistory = async (note: MemoryNote): Promise<void> => {
    const opening = historyOpen()[note.note_id] !== true;
    setHistoryOpen((prev) => ({ ...prev, [note.note_id]: opening }));
    if (opening && note.revisions.length === 0 && loadedRevisions()[note.note_id] === undefined && props.onLoadRevisions !== undefined) {
      await fetchHistoryPage(note.note_id, null, false);
    }
  };

  const submitEdit = async (event: SubmitEvent, note: MemoryNote): Promise<void> => {
    event.preventDefault();
    if (editBusy()) return;
    setEditBusy(true);
    const baseRev = editBaseRevisionId();
    const expectedVer = editExpectedVersion();
    const payload: EditNotePayload = {
      title: editTitle(),
      summary_line: editSummary(),
      body_markdown: editBody(),
      ...(baseRev === undefined ? {} : { base_revision_id: baseRev }),
      ...(expectedVer === undefined ? {} : { expected_lock_version: expectedVer }),
    };
    const res = await props.onEdit(note.note_id, payload);
    setEditBusy(false);
    // P2-07: Retain unsent draft in the edit form if mutation fails (CAS/conflict/expiry).
    if (res !== false) {
      setEditingNoteId(null);
    }
  };

  return (
    <div class="mx-auto flex w-full max-w-[740px] flex-col gap-lg px-xl py-xl">
      <div class="flex items-baseline justify-between gap-md border-b border-hairline pb-sm">
        <div>
          <h1 class="text-title-md text-on-surface">Distilled Engineering Memory</h1>
          <p class="mt-xs text-body-sm text-ink-secondary">
            Attributed project notes from Team Dreaming with verified source-session citations.
          </p>
        </div>
        <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
          {String(props.notes.length)} {props.notes.length === 1 ? "note" : "notes"}
        </span>
      </div>

      <Show when={props.errorMessage}>
        {(msg) => <p role="alert" class="rounded bg-rose-tint px-md py-sm text-label-sm text-rose milled-bevel">{msg()}</p>}
      </Show>
      <Show when={props.statusMessage}>
        {(msg) => <p role="status" class="rounded bg-surface-float px-md py-sm text-label-sm text-on-surface milled-bevel">{msg()}</p>}
      </Show>

      <Show when={!props.loading} fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading memory notes…</p>}>
        <Show
          when={props.notes.length > 0}
          fallback={
            <div class="rounded bg-surface p-xl text-center milled-bevel">
              <p class="text-title-sm text-on-surface">No memory notes yet</p>
              <p class="mt-xs text-body-sm text-ink-secondary">
                Team Dreaming publishes attributed notes once enough completed sessions accumulate.
              </p>
            </div>
          }
        >
          <div class="flex flex-col divide-y divide-hairline overflow-hidden rounded bg-surface milled-bevel dual-shadow">
            <For each={props.notes}>
              {(note) => {
                const current = (): MemoryNote["current_revision"] => note.current_revision;
                const isConflict = (): boolean => note.state === "proposed_conflict";
                const isSelected = (): boolean => props.selectedNoteId === note.note_id;
                const menuPopover = createPopoverController();
                const revCount = (): number => Math.max(note.revision_count, note.revisions.length);
                const revisionsList = (): readonly MemoryRevision[] => {
                  const raw = loadedRevisions()[note.note_id] ?? note.revisions;
                  const redacted = props.redactedRevisionIds;
                  return redacted === undefined || redacted.size === 0 ? raw : raw.filter((r) => !redacted.has(r.revision_id));
                };
                return (
                  <article class={["flex flex-col gap-sm p-lg", { "bg-surface-float/50": isSelected() }]}>
                    <div class="flex items-baseline justify-between gap-md">
                      <div class="flex min-w-0 items-center gap-sm">
                        <span
                          class={[
                            "size-1.5 shrink-0 rounded-full",
                            isConflict() ? "bg-amber jewel-amber" : "bg-emerald jewel-emerald breathe-pulse",
                          ]}
                          aria-hidden="true"
                        />
                        <h2 class="text-title-sm text-on-surface">{current()?.title ?? note.slug}</h2>
                        <Show when={note.pinned}>
                          <span class="shrink-0 font-mono text-mono-xs text-primary">Pinned</span>
                        </Show>
                      </div>
                      <time class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
                        {note.updated_at?.slice(0, 10) ?? ""}
                      </time>
                    </div>

                    <Show
                      when={editingNoteId() === note.note_id}
                      fallback={
                        <>
                          <Show when={current()?.summary_line}>
                            {(summary) => <p class="text-body-sm text-ink-secondary">{summary()}</p>}
                          </Show>
                          <Show when={current()?.body_markdown}>
                            {(md) => (
                              <div class="md-body text-body-sm text-ink-secondary">
                                <Markdown source={md()} blockKey={`mem:${note.note_id}:${String(current()?.revision ?? 0)}`} />
                              </div>
                            )}
                          </Show>
                        </>
                      }
                    >
                      <form
                        class="flex flex-col gap-sm rounded-sm bg-code-well p-md milled-bevel"
                        onSubmit={(e) => void submitEdit(e, note)}
                      >
                        <input
                          type="text"
                          aria-label="Note title"
                          value={editTitle()}
                          class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
                          onInput={(e) => setEditTitle(e.currentTarget.value)}
                        />
                        <input
                          type="text"
                          aria-label="Note summary"
                          value={editSummary()}
                          class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
                          onInput={(e) => setEditSummary(e.currentTarget.value)}
                        />
                        <textarea
                          rows="4"
                          aria-label="Note markdown body"
                          value={editBody()}
                          class="rounded-sm border border-hairline bg-canvas p-sm font-mono text-mono-xs text-on-surface"
                          onInput={(e) => setEditBody(e.currentTarget.value)}
                        />
                        <div class="flex justify-end gap-xs">
                          <button
                            type="button"
                            disabled={editBusy()}
                            class="min-h-9 rounded-sm bg-surface px-sm text-label-sm text-ink-secondary milled-bevel"
                            onClick={() => setEditingNoteId(null)}
                          >
                            Cancel
                          </button>
                          <button
                            type="submit"
                            disabled={editBusy()}
                            class="min-h-9 rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-60"
                          >
                            {editBusy() ? "Saving…" : "Save revision"}
                          </button>
                        </div>
                      </form>
                    </Show>

                    {/* Conflict resolution for proposed_conflict proposals */}
                    <Show when={note.pending_proposals.length > 0}>
                      <div class="flex flex-col gap-xs rounded-sm bg-amber-tint/70 px-md py-sm milled-bevel">
                        <For each={note.pending_proposals}>
                          {(proposal) => (
                            <div class="flex flex-wrap items-center justify-between gap-sm">
                              <div class="flex min-w-0 items-center gap-sm">
                                <span class="size-1.5 shrink-0 rounded-full bg-amber jewel-amber" aria-hidden="true" />
                                <span class="truncate text-body-sm text-on-surface">
                                  Conflict rev {String(proposal.revision)}: <span class="font-medium">{proposal.title}</span>
                                  <Show when={proposal.summary_line}>{(s) => <span class="text-ink-secondary"> — {s()}</span>}</Show>
                                </span>
                              </div>
                              <div class="flex shrink-0 items-center gap-xs">
                                <button
                                  type="button"
                                  class="h-7 rounded-sm border border-hairline bg-surface px-sm text-label-xs text-on-surface transition-colors duration-spring ease-spring hover:text-primary"
                                  onClick={() => void decideRevision(note, proposal, "approve")}
                                >
                                  Approve
                                </button>
                                <button
                                  type="button"
                                  class="h-7 rounded-sm border border-hairline bg-surface px-sm text-label-xs text-ink-secondary transition-colors duration-spring ease-spring hover:text-rose"
                                  onClick={() => void decideRevision(note, proposal, "reject")}
                                >
                                  Reject
                                </button>
                              </div>
                            </div>
                          )}
                        </For>
                      </div>
                    </Show>

                    {/* Single clean footer: source-session citation left, Verified/Conflict + quiet overflow menu right */}
                    <div class="flex flex-wrap items-center justify-between gap-sm pt-xs">
                      <div class="flex flex-wrap items-center gap-md">
                        <Show
                          when={(current()?.citations.length ?? 0) > 0}
                          fallback={<span class="font-mono text-mono-xs text-ink-secondary">{note.category.replaceAll("_", " ")}</span>}
                        >
                          <For each={current()?.citations ?? []}>
                            {(cite, index) => (
                              <button
                                type="button"
                                class="inline-flex items-center gap-xs font-mono text-mono-xs tabular-nums text-primary hover:underline"
                                onClick={() => props.onOpenCitation(cite.session_id, cite.incarnation_seq, cite.turn_seq)}
                              >
                                <Show when={index() === 0 && (current()?.citations.length ?? 0) > 1}>
                                  <span>{String(current()?.citations.length ?? 0)} source sessions ·</span>
                                </Show>
                                <span>{cite.session_id.slice(0, 8)} #t{String(cite.turn_seq)} →</span>
                              </button>
                            )}
                          </For>
                        </Show>
                      </div>
                      <div class="flex items-center gap-sm">
                        <span class={["font-mono text-mono-xs", isConflict() ? "text-amber-ink" : current()?.human_verified ? "text-emerald" : "text-ink-secondary"]}>
                          {isConflict() ? "Conflict" : current()?.human_verified ? "Verified" : note.state}
                        </span>
                        <Popover
                          controller={menuPopover}
                          open={menuOpenNoteId() === note.note_id}
                          onOpenChange={(next: boolean) => setMenuOpenNoteId(next ? note.note_id : null)}
                        >
                          <PopoverTrigger
                            aria-label={`Actions for ${current()?.title ?? note.slug}`}
                            class="inline-flex size-6 items-center justify-center rounded-xs text-on-surface/70 transition-colors duration-spring ease-spring hover:bg-surface-float hover:text-on-surface"
                          >
                            <Icon name="moreHorizontal" size={16} />
                          </PopoverTrigger>
                          <PopoverSurface align="end" class="w-44 p-xs">
                            <div class="flex flex-col gap-0.5">
                              <button
                                type="button"
                                class="flex h-7 w-full items-center rounded-xs px-sm text-left text-label-sm text-on-surface hover:bg-surface"
                                onClick={() => {
                                  setMenuOpenNoteId(null);
                                  void props.onPin(note, !note.pinned);
                                }}
                              >
                                {note.pinned ? "Unpin" : "Pin"}
                              </button>
                              <button
                                type="button"
                                class="flex h-7 w-full items-center rounded-xs px-sm text-left text-label-sm text-on-surface hover:bg-surface"
                                onClick={() => {
                                  setMenuOpenNoteId(null);
                                  startEdit(note);
                                }}
                              >
                                Edit
                              </button>
                              <button
                                type="button"
                                class="flex h-7 w-full items-center rounded-xs px-sm text-left text-label-sm text-ink-secondary hover:bg-surface hover:text-on-surface"
                                onClick={() => {
                                  setMenuOpenNoteId(null);
                                  setSupersedeFor((cur) => (cur === note.note_id ? null : note.note_id));
                                }}
                              >
                                Supersede
                              </button>
                              <Show when={revCount() > 1}>
                                <button
                                  type="button"
                                  class="flex h-7 w-full items-center justify-between rounded-xs px-sm text-left font-mono text-mono-xs text-ink-secondary hover:bg-surface hover:text-on-surface"
                                  onClick={() => {
                                    setMenuOpenNoteId(null);
                                    void toggleHistory(note);
                                  }}
                                >
                                  <span>{historyOpen()[note.note_id] ? "Hide history" : `History (${String(revCount())})`}</span>
                                </button>
                              </Show>
                            </div>
                          </PopoverSurface>
                        </Popover>
                      </div>
                    </div>

                    <Show when={supersedeFor() === note.note_id}>
                      <div class="flex items-center gap-sm pt-xs">
                        <select
                          aria-label="Replacement note"
                          value={supersedeTarget()}
                          class="min-h-9 flex-1 rounded-sm border border-hairline bg-canvas px-sm text-label-sm text-on-surface"
                          onChange={(e) => setSupersedeTarget(e.currentTarget.value)}
                        >
                          <option value="">Select replacement note…</option>
                          <For each={props.notes.filter((other) => other.note_id !== note.note_id)}>
                            {(other) => <option value={other.note_id}>{other.current_revision?.title ?? other.slug}</option>}
                          </For>
                        </select>
                        <button
                          type="button"
                          disabled={supersedeTarget() === ""}
                          class="min-h-9 rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary disabled:opacity-50"
                          onClick={() => {
                            if (supersedeTarget() === "") return;
                            void Promise.resolve(props.onSupersede(note, supersedeTarget())).then((ok) => {
                              if (ok !== false) {
                                setSupersedeFor(null);
                                setSupersedeTarget("");
                              }
                            });
                          }}
                        >
                          Confirm supersede
                        </button>
                      </div>
                    </Show>

                    <Show when={historyOpen()[note.note_id]}>
                      <Show
                        when={loadingRevisions()[note.note_id] !== true}
                        fallback={<p class="pt-xs font-mono text-mono-xs text-ink-secondary">Loading revision history…</p>}
                      >
                        <ul class="mt-xs flex flex-col gap-sm border-t border-hairline pt-sm font-mono text-mono-xs text-ink-secondary">
                          <For each={revisionsList()}>
                            {(rev) => {
                              const isExpanded = (): boolean => expandedRevisions()[rev.revision_id] === true;
                              return (
                                <li class="flex flex-col gap-xs rounded-xs bg-code-well/40 px-sm py-xs">
                                  <div class="flex flex-wrap items-center justify-between gap-sm">
                                    <span class="min-w-0 truncate">
                                      rev {String(rev.revision)} · {rev.authored_by_kind} · {rev.disposition} · {rev.title}
                                    </span>
                                    <div class="flex shrink-0 items-center gap-xs">
                                      <button
                                        type="button"
                                        aria-expanded={isExpanded() ? "true" : "false"}
                                        class="min-h-7 rounded-xs bg-surface-float px-sm text-label-xs text-on-surface milled-bevel hover:text-primary"
                                        onClick={() => setExpandedRevisions((prev) => ({ ...prev, [rev.revision_id]: !prev[rev.revision_id] }))}
                                      >
                                        {isExpanded() ? "Hide details" : "Inspect"}
                                      </button>
                                      {/* P2-08: Expose Approve/Reject directly on paged history rows for older pending proposals */}
                                      <Show when={rev.disposition === "proposed"}>
                                        <button
                                          type="button"
                                          class="min-h-7 rounded-xs bg-primary px-sm text-label-xs font-semibold text-on-primary"
                                          onClick={() => void decideRevision(note, rev, "approve")}
                                        >
                                          Approve
                                        </button>
                                        <button
                                          type="button"
                                          class="min-h-7 rounded-xs bg-surface-float px-sm text-label-xs text-rose milled-bevel"
                                          onClick={() => void decideRevision(note, rev, "reject")}
                                        >
                                          Reject
                                        </button>
                                      </Show>
                                      <span class="tabular-nums">{rev.inserted_at?.slice(0, 10) ?? ""}</span>
                                    </div>
                                  </div>
                                  <Show when={isExpanded()}>
                                    <div class="flex flex-col gap-xs border-t border-hairline pt-xs font-sans text-body-sm text-on-surface">
                                      <Show when={rev.summary_line}>
                                        {(summary) => <p class="text-label-sm text-ink-secondary">{summary()}</p>}
                                      </Show>
                                      <Markdown source={rev.body_markdown} blockKey={`rev:${rev.revision_id}`} />
                                      <Show
                                        when={rev.citations.length > 0}
                                        fallback={<p class="font-mono text-mono-xs text-ink-secondary">No citations attached.</p>}
                                      >
                                        <div class="flex flex-wrap gap-xs pt-xs">
                                          <For each={rev.citations}>
                                            {(cite) => (
                                              <button
                                                type="button"
                                                class="min-h-7 rounded-xs bg-surface-float px-sm font-mono text-mono-xs text-primary milled-bevel hover:underline"
                                                onClick={() => props.onOpenCitation(cite.session_id, cite.incarnation_seq, cite.turn_seq)}
                                              >
                                                {cite.session_id.slice(0, 8)} · inc {String(cite.incarnation_seq)} · #{String(cite.turn_seq)}
                                              </button>
                                            )}
                                          </For>
                                        </div>
                                      </Show>
                                    </div>
                                  </Show>
                                </li>
                              );
                            }}
                          </For>
                        </ul>
                        <Show when={revisionsCursor()[note.note_id] != null && props.onLoadRevisions !== undefined}>
                          <div class="pt-xs">
                            <button
                              type="button"
                              class="min-h-8 rounded-xs bg-surface-float px-sm font-mono text-mono-xs text-on-surface milled-bevel hover:text-primary"
                              onClick={() => void fetchHistoryPage(note.note_id, revisionsCursor()[note.note_id] ?? null, true)}
                            >
                              Load older revisions
                            </button>
                          </div>
                        </Show>
                      </Show>
                    </Show>
                  </article>
                );
              }}
            </For>
          </div>
          <Show when={props.hasMore === true && props.onLoadMore !== undefined}>
            <div class="flex justify-center">
              <button
                type="button"
                class="min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary"
                onClick={() => props.onLoadMore?.()}
              >
                Load more notes
              </button>
            </div>
          </Show>
        </Show>
      </Show>
    </div>
  );
}
