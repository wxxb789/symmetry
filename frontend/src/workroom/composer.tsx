import type { JSX } from "@solidjs/web";
import { createEffect, createMemo, createSignal, onSettled, Show, untrack } from "solid-js";
import * as v from "valibot";
import { readPreference, writePreference } from "../lib/persist.ts";
import { decodeWire } from "../lib/wire-json.ts";
import type { CommandEntry } from "../lib/workroom-channel.ts";

/** A posted draft's command identity, kept with the draft until its receipt settles it. */
const InFlightDraft = v.object({ client_msg_id: v.pipe(v.string(), v.minLength(1), v.maxLength(128)), body: v.string() });

/**
 * Message composer. A sent draft stays in the field (read-only) and in storage until Control
 * acknowledges it; a rejected message stays editable, and a message without a receipt is retried
 * under its original `client_msg_id`, so it can never be lost or delivered twice. The posted id is
 * stored with the draft: a later mount restores it as an unknown command instead of minting a new id.
 */
export function Composer(props: {
  readonly workroomId: string;
  readonly target: string;
  /** Sends `body`, or retries `clientMsgId`; returns the command's `client_msg_id`. */
  readonly onSend: (body: string, clientMsgId?: string) => string;
  /** Re-registers a message posted by an earlier mount whose receipt never arrived. */
  readonly restore: (clientMsgId: string, body: string) => void;
  readonly command: (clientMsgId: string) => CommandEntry | undefined;
}): JSX.Element {
  const draftKey = (): string => `draft:${props.workroomId}`;
  const inFlightKey = (): string => `draft-in-flight:${props.workroomId}`;
  const [draft, setDraft] = createSignal(readPreference(untrack(draftKey)) ?? "");
  const stored = untrack(() => {
    const raw = readPreference(inFlightKey());
    const decoded = raw === null ? null : decodeWire(InFlightDraft, raw);
    return decoded?.ok === true ? decoded.data : null;
  });
  // The reducer is outside this component: re-register the stored command once mounted.
  onSettled(() => {
    if (stored !== null) props.restore(stored.client_msg_id, stored.body);
  });
  const [sentId, setSentId] = createSignal<string | null>(stored?.client_msg_id ?? null);
  const [rejected, setRejected] = createSignal<string | null>(null);
  const sent = createMemo(() => {
    const id = sentId();
    return id === null ? undefined : props.command(id);
  });
  const status = (): CommandEntry["status"] | undefined => sent()?.status;
  let field: HTMLTextAreaElement | undefined;
  const update = (value: string): void => {
    setDraft(value);
    writePreference(draftKey(), value === "" ? null : value);
  };
  createEffect(status, (next) => {
    if (next === "synced") {
      setSentId(null);
      writePreference(inFlightKey(), null);
      update("");
      if (field !== undefined) field.value = "";
    } else if (next === "rejected") {
      setSentId(null);
      writePreference(inFlightKey(), null);
      setRejected(sent()?.reason ?? "rejected");
    }
  });
  const send = (): void => {
    const current = sent();
    // Pending, or a restored id not yet re-registered: never mint a second id for the same draft.
    if (current?.status === "pending" || (current === undefined && sentId() !== null)) return;
    if (current?.status === "unknown") {
      props.onSend(current.body ?? draft(), current.clientMsgId);
      return;
    }
    const body = draft().trim();
    if (body === "") return;
    setRejected(null);
    const clientMsgId = props.onSend(body);
    writePreference(inFlightKey(), JSON.stringify({ client_msg_id: clientMsgId, body }));
    setSentId(clientMsgId);
  };
  const insert = (text: string): void => {
    if (field === undefined || field.readOnly) return;
    const start = field.selectionStart;
    const next = `${field.value.slice(0, start)}${text}${field.value.slice(field.selectionEnd)}`;
    field.value = next;
    update(next);
    field.focus();
    field.setSelectionRange(start + text.length, start + text.length);
  };
  const locked = (): boolean => status() === "pending" || status() === "unknown";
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
          readonly={locked()}
          aria-describedby={`composer-status-${props.workroomId}`}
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
        <p id={`composer-status-${props.workroomId}`} role="status" class="px-md text-label-sm text-ink-secondary empty:hidden">
          <Show when={status() === "unknown"}>No receipt from Control · the message may not have arrived. Retry resends the same message once.</Show>
          <Show when={rejected()}>{(reason) => <span class="text-rose">Not sent · {reason()}. Edit and send again.</span>}</Show>
        </p>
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
          <button
            type="submit"
            disabled={status() === "pending"}
            class="inline-flex min-h-9 items-center justify-center gap-xs rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen hover:opacity-95 disabled:opacity-60"
          >
            {status() === "pending" ? "Sending…" : status() === "unknown" ? "Retry send" : "Send ⌘↵"}
          </button>
        </div>
      </form>
    </div>
  );
}
