// Docked floating composer. Posting is optimistic (<16 ms to a pending row); the
// draft persists per workroom; ⌘/Ctrl+Enter sends.
import type { JSX } from "@solidjs/web";
import { createSignal, untrack } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";

export function Composer(props: { readonly workroomId: string; readonly target: string; readonly onSend: (body: string) => void }): JSX.Element {
  const draftKey = (): string => `draft:${props.workroomId}`;
  // The page remounts the composer per workroom; the draft is read once on mount.
  const [draft, setDraft] = createSignal(readPreference(untrack(draftKey)) ?? "");
  let field: HTMLTextAreaElement | undefined;
  const update = (value: string): void => {
    setDraft(value);
    writePreference(draftKey(), value === "" ? null : value);
  };
  const send = (): void => {
    const body = draft().trim();
    if (body === "") return;
    props.onSend(body);
    update("");
    if (field !== undefined) field.value = "";
  };
  const insert = (text: string): void => {
    if (field === undefined) return;
    const start = field.selectionStart;
    const next = `${field.value.slice(0, start)}${text}${field.value.slice(field.selectionEnd)}`;
    field.value = next;
    update(next);
    field.focus();
    field.setSelectionRange(start + text.length, start + text.length);
  };
  return (
    <div class="composer-glow px-xl pb-lg pt-sm">
      <form
        class="frosted-xl mx-auto max-w-[var(--reading-measure)] rounded-md bg-surface-float/90 milled-bevel dual-shadow transition-colors duration-spring ease-spring focus-within:border-primary/60"
        onSubmit={(event) => {
          event.preventDefault();
          send();
        }}
      >
        <label class="sr-only" for={`composer-${props.workroomId}`}>
          Message {props.target}
        </label>
        <textarea
          ref={field}
          id={`composer-${props.workroomId}`}
          rows="2"
          value={draft()}
          placeholder={`Guide ${props.target}, @mention a teammate or agent, or type /skill…`}
          class="w-full resize-none border-0 bg-transparent px-md pb-sm pt-md text-body-sm text-on-surface outline-none placeholder:text-ink-secondary"
          onInput={(event) => update(event.currentTarget.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
              event.preventDefault();
              send();
            }
          }}
        />
        <div class="flex items-center justify-between gap-md px-md pb-sm pt-xs">
          <div class="flex items-center gap-sm">
            <button type="button" class="min-h-9 rounded-xs px-sm font-mono text-mono-xs text-ink-secondary hover:bg-surface hover:text-on-surface" onClick={() => insert("@")}>
              @<span class="sr-only"> mention</span>
            </button>
            <button type="button" class="min-h-9 rounded-xs px-sm font-mono text-mono-xs text-ink-secondary hover:bg-surface hover:text-on-surface" onClick={() => insert("/skill ")}>
              /skill
            </button>
            <span class="text-ink-muted" aria-hidden="true">
              ·
            </span>
            <span class="text-label-sm text-ink-secondary">
              Directing <span class="font-medium text-on-surface">{props.target}</span> · same worktree
            </span>
          </div>
          <button type="submit" class="inline-flex min-h-9 items-center justify-center gap-xs rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen hover:opacity-95">
            Send ⌘↵
          </button>
        </div>
      </form>
    </div>
  );
}
