import type { JSX } from "@solidjs/web";
import { createSignal, For, Show } from "solid-js";
import type { MemoryNote } from "../lib/portal-schemas.ts";
import { Markdown } from "../lib/safe-markdown.tsx";

export interface DreamingMemoryViewProps {
  readonly notes: readonly MemoryNote[];
  readonly loading: boolean;
  readonly selectedNoteId: string | null;
  readonly statusMessage: string | null;
  readonly onOpenCitation: (sessionId: string, incarnation: number, turnSeq: number) => void;
  readonly onPin: (noteId: string, pinned: boolean) => void;
  readonly onApprove: (revisionId: string) => void;
  readonly onReject: (revisionId: string) => void;
  readonly onEdit: (noteId: string, payload: { readonly title: string; readonly summary_line: string; readonly body_markdown: string }) => void;
  readonly onSupersede: (noteId: string, byNoteId: string) => void;
}

export function DreamingMemoryView(props: DreamingMemoryViewProps): JSX.Element {
  const [editingNoteId, setEditingNoteId] = createSignal<string | null>(null);
  const [editTitle, setEditTitle] = createSignal("");
  const [editSummary, setEditSummary] = createSignal("");
  const [editBody, setEditBody] = createSignal("");
  const [supersedeFor, setSupersedeFor] = createSignal<string | null>(null);
  const [supersedeTarget, setSupersedeTarget] = createSignal("");
  const [historyOpen, setHistoryOpen] = createSignal<Record<string, boolean>>({});

  const startEdit = (note: MemoryNote): void => {
    const rev = note.current_revision;
    setEditingNoteId(note.note_id);
    setEditTitle(rev?.title ?? note.slug);
    setEditSummary(rev?.summary_line ?? "");
    setEditBody(rev?.body_markdown ?? "");
  };

  const toggleHistory = (noteId: string): void => {
    setHistoryOpen((prev) => ({ ...prev, [noteId]: prev[noteId] !== true }));
  };

  return (
    <div class="mx-auto flex w-full max-w-[760px] flex-col gap-lg px-xl py-xl">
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
                return (
                  <article class={["flex flex-col gap-sm p-lg", { "bg-surface-float/50": isSelected() }]}>
                    <div class="flex items-baseline justify-between gap-md">
                      <div class="flex min-w-0 items-center gap-sm">
                        <span
                          class={[
                            "size-1.5 shrink-0 rounded-full",
                            isConflict() ? "bg-amber jewel-amber" : "bg-emerald jewel-emerald",
                          ]}
                          aria-hidden="true"
                        />
                        <h2 class="truncate text-title-sm text-on-surface">{current()?.title ?? note.slug}</h2>
                        <span class="rounded-xs bg-code-well px-xs py-0.5 font-mono text-mono-xs text-ink-secondary">{note.category}</span>
                        <Show when={note.pinned}>
                          <span class="rounded-xs bg-surface-float px-xs py-0.5 font-mono text-mono-xs text-primary milled-bevel">Pinned</span>
                        </Show>
                      </div>
                      <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
                        rev {String(current()?.revision ?? 1)} · {note.updated_at?.slice(0, 10) ?? ""}
                      </span>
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
                              <div class="md-body rounded-sm bg-code-well/60 p-md text-body-sm text-on-surface/90">
                                <Markdown source={md()} blockKey={`mem:${note.note_id}:${String(current()?.revision ?? 0)}`} />
                              </div>
                            )}
                          </Show>
                        </>
                      }
                    >
                      <form
                        class="flex flex-col gap-sm rounded-sm bg-code-well p-md milled-bevel"
                        onSubmit={(e) => {
                          e.preventDefault();
                          props.onEdit(note.note_id, { title: editTitle(), summary_line: editSummary(), body_markdown: editBody() });
                          setEditingNoteId(null);
                        }}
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
                          <button type="button" class="min-h-9 rounded-sm bg-surface px-sm text-label-sm text-ink-secondary milled-bevel" onClick={() => setEditingNoteId(null)}>
                            Cancel
                          </button>
                          <button type="submit" class="min-h-9 rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen">
                            Save revision
                          </button>
                        </div>
                      </form>
                    </Show>

                    {/* Clickable source-session citations */}
                    <Show when={(current()?.citations.length ?? 0) > 0}>
                      <div class="flex flex-wrap items-center gap-sm pt-xs">
                        <For each={current()?.citations ?? []}>
                          {(cite) => (
                            <button
                              type="button"
                              class="inline-flex min-h-8 items-center gap-xs rounded-xs bg-code-well px-sm font-mono text-mono-xs tabular-nums text-primary hover:underline"
                              onClick={() => props.onOpenCitation(cite.session_id, cite.incarnation_seq, cite.turn_seq)}
                            >
                              {cite.session_id.slice(0, 8)} #t{String(cite.turn_seq)} →
                            </button>
                          )}
                        </For>
                      </div>
                    </Show>

                    {/* Conflict resolution for proposed_conflict proposals */}
                    <Show when={note.pending_proposals.length > 0}>
                      <div class="flex flex-col gap-sm rounded-sm border border-hairline bg-amber-tint/70 p-md">
                        <p class="font-mono text-mono-xs text-amber-ink">
                          Conflict proposal awaiting human decision ({String(note.pending_proposals.length)})
                        </p>
                        <For each={note.pending_proposals}>
                          {(proposal) => (
                            <div class="flex flex-col gap-xs rounded-xs bg-surface p-sm milled-bevel">
                              <div class="flex items-baseline justify-between gap-sm">
                                <span class="text-label-sm font-semibold text-on-surface">
                                  Rev {String(proposal.revision)} · {proposal.title}
                                </span>
                                <div class="flex items-center gap-xs">
                                  <button
                                    type="button"
                                    class="min-h-8 rounded-xs bg-primary px-sm text-label-xs font-semibold text-on-primary"
                                    onClick={() => props.onApprove(proposal.revision_id)}
                                  >
                                    Approve
                                  </button>
                                  <button
                                    type="button"
                                    class="min-h-8 rounded-xs bg-surface-float px-sm text-label-xs text-rose milled-bevel"
                                    onClick={() => props.onReject(proposal.revision_id)}
                                  >
                                    Reject
                                  </button>
                                </div>
                              </div>
                              <p class="text-body-sm text-ink-secondary">{proposal.summary_line}</p>
                            </div>
                          )}
                        </For>
                      </div>
                    </Show>

                    {/* Footer controls: Pin, Edit, Supersede, Revision History */}
                    <div class="flex flex-wrap items-center justify-between gap-sm pt-xs">
                      <div class="flex flex-wrap items-center gap-xs">
                        <button
                          type="button"
                          class="min-h-8 rounded-xs bg-surface-float px-sm text-label-xs text-on-surface milled-bevel hover:text-primary"
                          onClick={() => props.onPin(note.note_id, !note.pinned)}
                        >
                          {note.pinned ? "Unpin" : "Pin"}
                        </button>
                        <button
                          type="button"
                          class="min-h-8 rounded-xs bg-surface-float px-sm text-label-xs text-on-surface milled-bevel hover:text-primary"
                          onClick={() => startEdit(note)}
                        >
                          Edit
                        </button>
                        <button
                          type="button"
                          class="min-h-8 rounded-xs bg-surface-float px-sm text-label-xs text-ink-secondary milled-bevel hover:text-on-surface"
                          onClick={() => setSupersedeFor((cur) => (cur === note.note_id ? null : note.note_id))}
                        >
                          Supersede
                        </button>
                        <Show when={note.revisions.length > 1}>
                          <button
                            type="button"
                            class="min-h-8 rounded-xs px-sm font-mono text-mono-xs text-ink-secondary hover:text-on-surface"
                            onClick={() => toggleHistory(note.note_id)}
                          >
                            {historyOpen()[note.note_id] ? "Hide history" : `History (${String(note.revisions.length)})`}
                          </button>
                        </Show>
                      </div>
                      <span class={["font-mono text-mono-xs", isConflict() ? "text-amber-ink" : current()?.human_verified ? "text-emerald" : "text-ink-secondary"]}>
                        {isConflict() ? "Conflict" : current()?.human_verified ? "Verified" : note.state}
                      </span>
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
                            props.onSupersede(note.note_id, supersedeTarget());
                            setSupersedeFor(null);
                            setSupersedeTarget("");
                          }}
                        >
                          Confirm supersede
                        </button>
                      </div>
                    </Show>

                    <Show when={historyOpen()[note.note_id]}>
                      <ul class="mt-xs flex flex-col gap-xs border-t border-hairline pt-sm font-mono text-mono-xs text-ink-secondary">
                        <For each={note.revisions}>
                          {(rev) => (
                            <li class="flex items-baseline justify-between gap-sm">
                              <span>
                                rev {String(rev.revision)} · {rev.authored_by_kind} · {rev.disposition} · {rev.title}
                              </span>
                              <span class="tabular-nums">{rev.inserted_at?.slice(0, 10) ?? ""}</span>
                            </li>
                          )}
                        </For>
                      </ul>
                    </Show>
                  </article>
                );
              }}
            </For>
          </div>
        </Show>
      </Show>
    </div>
  );
}
