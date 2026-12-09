// Timeline row renderers. Attribution comes only from structured room_event fields
// (author_kind, author_display_name, author_agent_profile) — never from message text.
// No row uses backdrop-filter: blur stays on fixed chrome (Gate 4 perf guard).
import type { JSX } from "@solidjs/web";
import { Match, Show, Switch, untrack } from "solid-js";
import { Blocks, Markdown } from "../lib/safe-markdown.tsx";
import { createStreamingBlocks } from "./streaming-markdown.ts";
import type { RowModel } from "../lib/workroom-store.ts";
import type { RoomEvent } from "../lib/wire-schemas.ts";

const PROFILE_LABEL: Record<string, string> = { codex: "Codex", claude_code: "Claude Code", omp: "OMP" };

export function profileLabel(profile: string | null | undefined): string {
  return profile == null ? "Agent" : (PROFILE_LABEL[profile] ?? profile);
}

export function authorLabel(event: RoomEvent): string {
  if (event.author_kind === "agent") return `Agent · ${profileLabel(event.author_agent_profile)}`;
  if (event.author_kind === "system") return "System";
  const name = event.author_display_name ?? event.author_user_id ?? "Unknown";
  return event.relayed_from_user_id == null ? `Human · ${name}` : `Human · ${name} (relayed)`;
}

const timeFormat = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", hour12: false });

function TurnHeader(props: { readonly label: string; readonly at?: string; readonly status?: JSX.Element }): JSX.Element {
  return (
    <div class="flex items-baseline justify-between gap-md">
      <div class="flex items-baseline gap-sm">
        <span class="text-label-sm font-semibold text-on-surface">{props.label}</span>
        {props.status}
      </div>
      <Show when={props.at}>{(at) => <time class="font-mono text-mono-xs tabular-nums text-ink-secondary" datetime={at()}>{timeFormat.format(new Date(at()))}</time>}</Show>
    </div>
  );
}

function Notice(props: { readonly children: JSX.Element }): JSX.Element {
  return <p class="font-mono text-mono-xs tabular-nums text-ink-secondary">{props.children}</p>;
}

/** A payload field as display text: strings and numbers verbatim, anything else `fallback`. */
export function fieldText(payload: Readonly<Record<string, unknown>>, key: string, fallback = ""): string {
  const value = payload[key];
  return typeof value === "string" || typeof value === "number" ? String(value) : fallback;
}

function SwitchSeam(props: { readonly event: RoomEvent }): JSX.Element {
  const payload = (): Record<string, unknown> => props.event.payload;
  const num = (key: string): string => {
    const value = payload()[key];
    return typeof value === "number" ? String(value) : "?";
  };
  return (
    <div class="flex items-center gap-md py-xs" role="separator" aria-label="Agent switch">
      <div class="h-px flex-1 fade-hairline-left" />
      <div class="rounded-full bg-surface-float px-md py-xs text-center font-mono text-mono-xs tabular-nums text-ink-secondary milled-bevel">
        <span class="text-primary">✦</span> Switched agent: {profileLabel(fieldText(payload(), "from_profile"))} → {profileLabel(fieldText(payload(), "to_profile"))} · same worktree ·{" "}
        {num("turns_converted")}/{num("turns_total")} turns · {num("tools")} tools
      </div>
      <div class="h-px flex-1 fade-hairline-right" />
    </div>
  );
}

function PlanNotice(props: { readonly event: RoomEvent }): JSX.Element {
  const steps = (): number => {
    const value = props.event.payload["steps"];
    return Array.isArray(value) ? value.length : 0;
  };
  return <Notice>Plan updated · {String(steps())} steps · {authorLabel(props.event)}</Notice>;
}

function EventRow(props: { readonly event: RoomEvent; readonly rowKey: string }): JSX.Element {
  const body = (): string => {
    const value = props.event.payload["body"];
    return typeof value === "string" ? value : "";
  };
  return (
    <Switch fallback={<Notice>{props.event.kind.replaceAll("_", " ")} · {authorLabel(props.event)}</Notice>}>
      <Match when={props.event.kind === "message" || props.event.kind === "held_draft" || props.event.kind === "thread_summary"}>
        <article class="flex flex-col gap-xs" aria-label={authorLabel(props.event)}>
          <TurnHeader
            label={authorLabel(props.event)}
            at={props.event.occurred_at}
            status={props.event.kind === "held_draft" ? <span class="font-mono text-mono-xs text-amber">held draft</span> : undefined}
          />
          <div class="md-body text-body-md text-on-surface/90">
            <Markdown source={body()} blockKey={props.rowKey} />
          </div>
        </article>
      </Match>
      <Match when={props.event.kind === "switch_receipt"}>
        <SwitchSeam event={props.event} />
      </Match>
      <Match when={props.event.kind === "plan_updated"}>
        <PlanNotice event={props.event} />
      </Match>
      <Match when={props.event.kind === "redaction_applied"}>
        <Notice>A message was redacted by an administrator.</Notice>
      </Match>
      <Match when={props.event.kind === "driver_changed"}>
        <Notice>Driver changed · revision {fieldText(props.event.payload, "driver_revision", "?")}</Notice>
      </Match>
    </Switch>
  );
}

function StreamRow(props: { readonly text: string; readonly rowKey: string }): JSX.Element {
  // A row's key is its identity: the keyed <For> remounts a row rather than re-keying it.
  const blocks = createStreamingBlocks(() => props.text, `row-stream:${untrack(() => props.rowKey)}`);
  return (
    <article class="relative flex flex-col gap-md rounded py-sm pl-lg streaming-glow" aria-label="Agent turn, streaming" aria-busy="true">
      <div class="absolute inset-y-1 left-0 w-0.5 rounded-full bg-primary jewel-sapphire breathe-pulse" aria-hidden="true" />
      <TurnHeader label="Agent" status={<span class="font-mono text-mono-xs text-primary">Streaming live · tentative</span>} />
      <div class="md-body text-body-md text-on-surface/90">
        <Blocks tokens={blocks().stable} blockKey={`${props.rowKey}:s`} />
        <Blocks tokens={blocks().tail} blockKey={`${props.rowKey}:t`} />
      </div>
    </article>
  );
}

function PendingRow(props: { readonly model: Extract<RowModel, { kind: "pending" }> }): JSX.Element {
  const rejected = (): boolean => props.model.command.status === "rejected";
  return (
    <article class={["flex flex-col gap-xs", { "opacity-70": !rejected() }]} aria-label="Your message">
      <TurnHeader
        label="You"
        status={
          <span class={["font-mono text-mono-xs", rejected() ? "text-rose" : "text-ink-secondary"]} role={rejected() ? "alert" : "status"}>
            {rejected() ? `Not sent · ${props.model.command.reason ?? "rejected"}` : "Sending…"}
          </span>
        }
      />
      <p class="whitespace-pre-wrap text-body-md text-on-surface/90">{props.model.command.body}</p>
    </article>
  );
}

/** One timeline row; every reactive read is scoped to this row's own key. */
export function RowBody(props: { readonly model: RowModel; readonly streamText: string | undefined; readonly rowKey: string }): JSX.Element {
  return (
    <Switch>
      <Match when={props.model.kind === "event" ? props.model : undefined}>{(model) => <EventRow event={model().event} rowKey={props.rowKey} />}</Match>
      <Match when={props.model.kind === "tombstone"}>
        <Notice>Content quarantined · seq {String(props.model.kind === "tombstone" ? props.model.seq : 0)}</Notice>
      </Match>
      <Match when={props.model.kind === "stream"}>
        <StreamRow text={props.streamText ?? ""} rowKey={props.rowKey} />
      </Match>
      <Match when={props.model.kind === "pending" ? props.model : undefined}>{(model) => <PendingRow model={model()} />}</Match>
    </Switch>
  );
}

export function estimateRowSize(model: RowModel | undefined): number {
  if (model === undefined) return 96;
  if (model.kind === "tombstone" || model.kind === "pending") return 72;
  if (model.kind === "stream") return 160;
  const event = model.event;
  if (event.kind !== "message" && event.kind !== "held_draft" && event.kind !== "thread_summary") return 52;
  const body = event.payload["body"];
  if (typeof body !== "string") return 80;
  let lines = 0;
  let codeLines = 0;
  let inFence = false;
  for (const line of body.split("\n")) {
    if (line.startsWith("```")) {
      inFence = !inFence;
      codeLines += 1;
      continue;
    }
    if (inFence) codeLines += 1;
    else lines += Math.max(1, Math.ceil(line.length / 78));
  }
  return 62 + lines * 22 + (codeLines > 0 ? 48 + codeLines * 18 : 0);
}

