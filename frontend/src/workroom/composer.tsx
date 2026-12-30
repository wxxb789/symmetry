import type { JSX } from "@solidjs/web";
import { createEffect, createMemo, createSignal, onSettled, Show, untrack } from "solid-js";
import * as v from "valibot";
import { readPreference, writePreference } from "../lib/persist.ts";
import { decodeWire } from "../lib/wire-json.ts";
import type { CommandEntry } from "../lib/workroom-channel.ts";

/** Persisted in-flight command identity, tracking whether it originated from the live draft or queued steer. */
const InFlightRecord = v.object({
  client_msg_id: v.pipe(v.string(), v.minLength(1), v.maxLength(128)),
  body: v.string(),
  origin: v.optional(v.picklist(["draft", "queued"])),
});
type InFlightOrigin = "draft" | "queued";

interface InFlightState {
  readonly clientMsgId: string;
  readonly body: string;
  readonly origin: InFlightOrigin;
}

/**
 * Message composer with explicit, isolated `draft`, `queued`, and `inFlight` state machines (P2-03).
 *
 * - Sending, ACKing, or rejecting an in-flight queued steer NEVER clears or overwrites a newer live draft.
 * - Rejecting a queued steer restores its text cleanly into the queued slot (unless the user already replaced it).
 * - Both live draft and queued steer persist across navigation/remount.
 * - When Control confirms active turns have ended (`streamingActive` transitions `true -> false`),
 *   a persisted queued steer drains automatically if no command is currently in flight.
 */
export function Composer(props: {
  readonly workroomId: string;
  readonly target: string;
  readonly streamingActive?: boolean;
  /** True only when the Workroom channel is live/synchronized so a zero turn count means confirmed idle (P2-03). */
  readonly confirmedLive?: boolean;
  /** Sends `body` as a new message; returns its `client_msg_id`. */
  readonly onSend: (body: string) => string;
  /** Resends an unacknowledged message under its `client_msg_id`. */
  readonly onRetry: (clientMsgId: string) => void;
  /** Re-registers a message posted by an earlier mount whose receipt never arrived. */
  readonly restore: (clientMsgId: string, body: string) => void;
  readonly command: (clientMsgId: string) => CommandEntry | undefined;
}): JSX.Element {
  const draftKey = (): string => `draft:${props.workroomId}`;
  const queuedKey = (): string => `queued-steer:${props.workroomId}`;
  const inFlightKey = (): string => `draft-in-flight:${props.workroomId}`;

  const [draft, setDraft] = createSignal(readPreference(untrack(draftKey)) ?? "");
  const [queued, setQueued] = createSignal<string | null>(readPreference(untrack(queuedKey)));
  const stored = untrack((): InFlightState | null => {
    const raw = readPreference(inFlightKey());
    const decoded = raw === null ? null : decodeWire(InFlightRecord, raw);
    if (decoded?.ok !== true) return null;
    return {
      clientMsgId: decoded.data.client_msg_id,
      body: decoded.data.body,
      origin: decoded.data.origin ?? "draft",
    };
  });
  const [inFlight, setInFlight] = createSignal<InFlightState | null>(stored);
  const [rejected, setRejected] = createSignal<string | null>(null);

  onSettled(() => {
    if (stored !== null) props.restore(stored.clientMsgId, stored.body);
  });

  const activeCommand = createMemo(() => {
    const current = inFlight();
    return current === null ? undefined : props.command(current.clientMsgId);
  });
  const status = (): CommandEntry["status"] | undefined => activeCommand()?.status;

  let field: HTMLTextAreaElement | undefined;

  const updateDraft = (value: string): void => {
    setDraft(value);
    writePreference(draftKey(), value === "" ? null : value);
  };

  const updateQueued = (value: string | null): void => {
    const normalized = value !== null && value.trim() !== "" ? value : null;
    setQueued(normalized);
    writePreference(queuedKey(), normalized);
  };

  const startInFlight = (body: string, origin: InFlightOrigin): void => {
    setRejected(null);
    const clientMsgId = props.onSend(body);
    const next: InFlightState = { clientMsgId, body, origin };
    writePreference(inFlightKey(), JSON.stringify({ client_msg_id: clientMsgId, body, origin }));
    setInFlight(next);
  };

  // Isolate ACK/rejection settlement strictly by `origin`:
  // - `draft` origin clears ONLY the matching live draft text.
  // - `queued` origin NEVER clears or overwrites the live draft; on rejection it restores the queued payload!
  createEffect(
    () => [status(), inFlight(), activeCommand()?.reason] as const,
    ([next, current, cmdReason]) => {
    if (current === null) return;
    if (next === "synced") {
      setInFlight(null);
      writePreference(inFlightKey(), null);
      if (current.origin === "draft" && untrack(draft).trim() === current.body) {
        updateDraft("");
        if (field !== undefined) field.value = "";
      }
    } else if (next === "rejected") {
      const reason = cmdReason ?? "rejected";
      setInFlight(null);
      writePreference(inFlightKey(), null);
      setRejected(reason);
      if (current.origin === "queued" && untrack(queued) === null) {
        // Remember rejection so an already-idle room does not immediately tight-loop auto-retry
        // a rejected queued steer until the turn state changes or the operator intervenes.
        setBlockedAutoDrain(true);
        updateQueued(current.body);
      }
    }
  },
  );

  const [blockedAutoDrain, setBlockedAutoDrain] = createSignal(false);

  // Clear the rejection hold on a true -> false transition (a turn just ended) or when a new turn starts.
  createEffect(
    () => props.streamingActive === true,
    () => {
      setBlockedAutoDrain(false);
    },
  );

  // P2-03: Auto-drain queued steer whenever BOTH confirmed-idle AND `!inFlight` hold
  // (not only on an active->idle edge!). Covers:
  //   1. Active turn ends while ordinary draft B is in flight -> B ACKs -> A drains immediately.
  //   2. Persisted queue restored into an already-confirmed-idle live room -> A drains immediately.
  // Never treats an offline/connecting/rejoining zero turn count as confirmed idle!
  createEffect(
    () => [props.confirmedLive !== false, props.streamingActive === true, queued(), inFlight(), blockedAutoDrain()] as const,
    ([isConfirmedLive, nowStreaming, buffered, currentInFlight, holdDrain]) => {
      if (!isConfirmedLive || nowStreaming || buffered === null || currentInFlight !== null || holdDrain) return;
      updateQueued(null);
      startInFlight(buffered, "queued");
    },
  );

  const sendDraft = (): void => {
    const current = inFlight();
    const cmd = activeCommand();
    if (current !== null) {
      if (cmd?.status === "unknown") {
        props.onRetry(current.clientMsgId);
      }
      return;
    }
    const body = draft().trim();
    if (body === "") return;
    // Ordinary Send of live draft B leaves any separately queued payload untouched!
    startInFlight(body, "draft");
  };

  const queueSteer = (): void => {
    if (inFlight() !== null || queued() !== null) return;
    const body = draft().trim();
    if (body === "") return;
    updateQueued(body);
    updateDraft("");
    if (field !== undefined) field.value = "";
  };

  const flushQueuedSteer = (): void => {
    const buffered = queued();
    if (buffered === null || inFlight() !== null) return;
    updateQueued(null);
    startInFlight(buffered, "queued");
  };

  const insert = (text: string): void => {
    if (field === undefined || field.readOnly) return;
    const start = field.selectionStart;
    const next = `${field.value.slice(0, start)}${text}${field.value.slice(field.selectionEnd)}`;
    field.value = next;
    updateDraft(next);
    field.focus();
    field.setSelectionRange(start + text.length, start + text.length);
  };

  // Lock the live textarea ONLY when the live draft itself is in flight/unknown;
  // an in-flight queued steer lets the operator continue drafting B unimpeded!
  const draftLocked = (): boolean => {
    const current = inFlight();
    if (current === null || current.origin !== "draft") return false;
    return status() === "pending" || status() === "unknown";
  };

  const canQueue = (): boolean => props.streamingActive === true && inFlight() === null && queued() === null && draft().trim() !== "";

  return (
    <div class="composer-glow px-xl pb-lg pt-sm">
      <form
        class="frosted-xl mx-auto max-w-[var(--reading-measure)] rounded-md bg-surface-float/90 milled-bevel dual-shadow transition-colors duration-spring ease-spring focus-within:border-primary/60"
        onSubmit={(event) => {
          event.preventDefault();
          sendDraft();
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
          readonly={draftLocked()}
          aria-describedby={`composer-status-${props.workroomId}`}
          placeholder={`Guide ${props.target}, @mention a teammate or agent, or type /skill…`}
          class="w-full resize-none border-0 bg-transparent px-md pb-sm pt-md text-body-sm text-on-surface outline-none placeholder:text-ink-secondary"
          onInput={(event) => updateDraft(event.currentTarget.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
              event.preventDefault();
              sendDraft();
            }
          }}
        />
        <p id={`composer-status-${props.workroomId}`} role="status" class="px-md text-label-sm text-ink-secondary empty:hidden">
          <Show when={status() === "unknown"}>
            No receipt from Control ({inFlight()?.origin === "queued" ? "queued steer" : "message"}) · delivery unknown. Retry resends the same command ID once.
          </Show>
          <Show when={rejected()}>{(reason) => <span class="text-rose">Not sent · {reason()}. Edit and send again.</span>}</Show>
        </p>
        <Show when={queued()}>
          {(buffered) => (
            <div class="mx-md mb-xs flex items-center justify-between gap-sm rounded-sm border border-hairline bg-amber-tint/70 px-sm py-xs text-label-sm">
              <span class="truncate text-on-surface">
                <span class="font-mono text-mono-xs text-amber-ink">Queued steer</span> · {buffered()}
              </span>
              <div class="flex shrink-0 items-center gap-xs">
                <button
                  type="button"
                  disabled={inFlight() !== null}
                  class="min-h-8 rounded-xs bg-surface-float px-sm text-label-xs text-on-surface milled-bevel hover:text-primary disabled:opacity-50"
                  onClick={flushQueuedSteer}
                >
                  Send now
                </button>
                <button
                  type="button"
                  disabled={draftLocked()}
                  class="min-h-8 rounded-xs px-xs text-label-xs text-ink-secondary hover:text-on-surface disabled:opacity-50"
                  onClick={() => {
                    const prevDraft = draft().trim();
                    const merged = prevDraft === "" ? buffered() : `${buffered()}\n${prevDraft}`;
                    updateDraft(merged);
                    if (field !== undefined) field.value = merged;
                    updateQueued(null);
                  }}
                >
                  Edit
                </button>
                <button
                  type="button"
                  class="min-h-8 rounded-xs px-xs text-label-xs text-rose hover:underline"
                  onClick={() => updateQueued(null)}
                >
                  Clear
                </button>
              </div>
            </div>
          )}
        </Show>
        <div class="flex items-center justify-between gap-md px-md pb-sm pt-xs">
          <div class="flex items-center gap-sm">
            <button type="button" class="h-7 rounded-xs px-xs font-mono text-mono-xs text-ink-secondary transition-colors duration-spring ease-spring hover:bg-surface hover:text-on-surface" onClick={() => insert("@")}>
              @<span class="sr-only"> mention</span>
            </button>
            <button type="button" class="h-7 rounded-xs px-xs font-mono text-mono-xs text-ink-secondary transition-colors duration-spring ease-spring hover:bg-surface hover:text-on-surface" onClick={() => insert("/skill ")}>
              /skill
            </button>
            <span class="text-ink-muted" aria-hidden="true">
              ·
            </span>
            <span class="text-label-sm text-ink-secondary">
              Directing <span class="font-medium text-on-surface">{props.target}</span> · {props.streamingActive === true ? "turn active · steer ready" : "same worktree"}
            </span>
          </div>
          <div class="flex items-center gap-xs">
            <Show when={props.streamingActive === true && status() !== "unknown"}>
              <button
                type="button"
                disabled={!canQueue()}
                class="inline-flex h-7 items-center justify-center rounded-sm bg-surface px-sm py-xs text-label-sm text-ink-secondary milled-bevel transition-colors duration-spring ease-spring hover:text-on-surface disabled:opacity-50"
                onClick={queueSteer}
              >
                {queued() !== null ? "Steer queued" : "Queue steer"}
              </button>
            </Show>
            <button
              type="submit"
              disabled={status() === "pending"}
              class="inline-flex h-7 items-center justify-center gap-xs rounded-sm bg-primary px-md py-xs text-label-sm font-semibold text-on-primary sapphire-sheen transition-opacity duration-spring ease-spring hover:opacity-95 disabled:opacity-60"
            >
              {status() === "pending" ? "Sending…" : status() === "unknown" ? "Retry send" : "Send ⌘↵"}
            </button>
          </div>
        </div>
      </form>
    </div>
  );
}
