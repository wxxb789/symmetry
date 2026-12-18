import type { JSX } from "@solidjs/web";
import { createEffect, createSignal, For, Match, Show, Switch, untrack } from "solid-js";
import { Blocks, Markdown } from "../lib/safe-markdown.tsx";
import { createStreamingBlocks } from "./streaming-markdown.ts";
import type { RowModel } from "../lib/workroom-store.ts";
import type { RoomEvent } from "../lib/wire-schemas.ts";
import { harnessLabel } from "../lib/protocol.ts";

import { extractFidelityReceipt } from "../lib/switch-receipt.ts";

export function profileLabel(profile: string | null | undefined): string {
  return harnessLabel(profile);
}

export type UserNameLookup = ReadonlyMap<string, string>;

export function resolveUserName(userId: string | null | undefined, displayName?: string | null, lookup?: UserNameLookup): string {
  if (displayName != null && displayName.trim() !== "") return displayName;
  if (userId != null && userId !== "") {
    const found = lookup?.get(userId);
    if (found !== undefined && found.trim() !== "") return found;
    return userId.length > 12 ? userId.slice(0, 8) : userId;
  }
  return "Unknown";
}

export function authorLabel(event: RoomEvent, lookup?: UserNameLookup): string {
  if (event.author_kind === "agent") return `Agent · ${profileLabel(event.author_agent_profile)}`;
  if (event.author_kind === "system") return "System";
  return `Human · ${resolveUserName(event.author_user_id, null, lookup)}`;
}

const payloadOf = (event: RoomEvent): Readonly<Record<string, unknown>> => event.payload;

export function isCompactRowModel(model: RowModel | undefined): boolean {
  if (model === undefined) return false;
  if (model.kind === "tombstone") return true;
  if (model.kind !== "event") return false;
  return (
    model.event.kind !== "message" &&
    model.event.kind !== "held_draft" &&
    model.event.kind !== "thread_summary" &&
    model.event.kind !== "switch_receipt"
  );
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

function Notice(props: { readonly children: JSX.Element; readonly accent?: "amber" | "default" }): JSX.Element {
  return (
    <div class="flex items-center gap-sm py-xs">
      <div class="h-px w-4 shrink-0 bg-hairline" aria-hidden="true" />
      <p
        class={[
          "inline-flex items-center gap-xs rounded-full border border-hairline px-sm py-0.5 font-mono text-mono-xs tabular-nums",
          props.accent === "amber" ? "bg-amber-tint/70 text-amber-ink" : "bg-surface-float/60 text-ink-secondary",
        ]}
      >
        {props.children}
      </p>
      <div class="h-px flex-1 bg-hairline/60" aria-hidden="true" />
    </div>
  );
}

/** A payload field as display text: strings and numbers verbatim, anything else `fallback`. */
export function fieldText(payload: Readonly<Record<string, unknown>>, key: string, fallback = ""): string {
  const value = payload[key];
  return typeof value === "string" || typeof value === "number" ? String(value) : fallback;
}

function formatSwitchStage(name: string, st: string): string {
  return `${name}:${st === "yes" ? "✓" : st === "no" ? "✗" : "…"}`;
}

function SwitchSeam(props: { readonly event: RoomEvent }): JSX.Element {
  const receipt = () => extractFidelityReceipt(props.event.payload);
  const stageSummary = (): string => {
    const r = receipt();
    return [
      formatSwitchStage("converted", r.converted),
      formatSwitchStage("installed", r.installed),
      formatSwitchStage("loaded", r.loaded),
      formatSwitchStage("resumed", r.resumed),
    ].join(" ");
  };
  return (
    <div class="flex items-center gap-md py-xs" role="separator" aria-label="Agent switch">
      <div class="h-px flex-1 fade-hairline-left" />
      <div class="rounded-full bg-surface-float px-md py-xs text-center font-mono text-mono-xs tabular-nums text-ink-secondary milled-bevel">
        <span class="text-primary">✦</span> Switched agent:{" "}
        {receipt().fromProfile ? `${profileLabel(receipt().fromProfile)} → ` : ""}
        {profileLabel(receipt().toProfile)} · same worktree · {stageSummary()}
        <Show when={receipt().losses.length > 0}> · {String(receipt().losses.length)} losses</Show>
      </div>
      <div class="h-px flex-1 fade-hairline-right" />
    </div>
  );
}

interface ToolCallDetail {
  readonly name: string;
  readonly status: string | null;
  readonly args: string | null;
  readonly result: string | null;
  readonly durationMs: number | null;
}

function parseToolCalls(raw: unknown): ToolCallDetail[] {
  if (!Array.isArray(raw)) return [];
  const out: ToolCallDetail[] = [];
  for (const item of raw) {
    if (typeof item === "string") {
      out.push({ name: item, status: null, args: null, result: null, durationMs: null });
    } else if (typeof item === "object" && item !== null) {
      const rec = item as Record<string, unknown>;
      const name = typeof rec["name"] === "string" ? rec["name"] : "tool";
      const status = typeof rec["status"] === "string" ? rec["status"] : null;
      const args =
        typeof rec["args"] === "string"
          ? rec["args"]
          : rec["args"] !== undefined
            ? JSON.stringify(rec["args"])
            : null;
      const result =
        typeof rec["result"] === "string"
          ? rec["result"]
          : rec["result"] !== undefined
            ? JSON.stringify(rec["result"])
            : null;
      const durationMs = typeof rec["duration_ms"] === "number" ? rec["duration_ms"] : null;
      out.push({ name, status, args, result, durationMs });
    }
  }
  return out;
}

function isActiveToolStatus(status: string | null): boolean {
  if (status === null) return false;
  const normalized = status.toLowerCase();
  return normalized === "running" || normalized === "in_progress" || normalized === "pending" || normalized === "active";
}

function CollapsibleTools(props: { readonly tools: readonly ToolCallDetail[]; readonly summary: string; readonly defaultOpen: boolean }): JSX.Element {
  const [override, setOverride] = createSignal<boolean | null>(null);
  createEffect(
    () => props.defaultOpen,
    () => {
      setOverride(null);
    },
  );
  const isOpen = (): boolean => override() ?? props.defaultOpen;
  const hasActiveTool = (): boolean => props.tools.some((item) => isActiveToolStatus(item.status));
  return (
    <div class={["overflow-hidden rounded-sm bg-surface-float/80 milled-bevel", { "tool-shimmer": hasActiveTool() }]}>
      <button
        type="button"
        aria-expanded={isOpen() ? "true" : "false"}
        class="flex h-7 w-full items-center justify-between gap-sm px-md py-xs text-left font-mono text-mono-xs tabular-nums text-ink-secondary transition-colors duration-spring ease-spring hover:bg-surface-float hover:text-on-surface"
        onClick={() => setOverride(!isOpen())}
      >
        <span class="truncate">{props.summary}</span>
        <span aria-hidden="true">{isOpen() ? "▾" : "▸"}</span>
      </button>
      <Show when={isOpen()}>
        <ul class="flex flex-col gap-xs border-t border-hairline px-md py-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
          <For each={props.tools}>
            {(item) => (
              <li class="flex flex-col gap-0.5">
                <div class="flex items-baseline justify-between gap-sm text-on-surface">
                  <span>
                    {item.name}
                    {item.status ? ` → ${item.status}` : ""}
                  </span>
                  <Show when={item.durationMs !== null}>
                    <span class="text-ink-secondary">{String(item.durationMs)} ms</span>
                  </Show>
                </div>
                <Show when={item.args}>{(a) => <pre class="truncate text-ink-secondary">args: {a()}</pre>}</Show>
                <Show when={item.result}>{(r) => <pre class="truncate text-ink-secondary">result: {r()}</pre>}</Show>
              </li>
            )}
          </For>
        </ul>
      </Show>
    </div>
  );
}

function PlanNotice(props: { readonly event: RoomEvent; readonly userNames?: UserNameLookup }): JSX.Element {
  const count = (): number => {
    const items = payloadOf(props.event)["items"];
    if (Array.isArray(items)) return items.length;
    return 0;
  };
  return <Notice>Plan updated · {String(count())} items · {authorLabel(props.event, props.userNames)}</Notice>;
}

function skimPreview(markdown: string): string {
  const line = markdown
    .split("\n")
    .map((l) => l.trim())
    .find((l) => l !== "" && !l.startsWith("```"));
  if (line === undefined) return "";
  return line.length > 200 ? `${line.slice(0, 200)}…` : line;
}

function EventRow(props: {
  readonly event: RoomEvent;
  readonly rowKey: string;
  readonly lens: string;
  readonly userNames?: UserNameLookup;
  readonly onRedact?: (seq: number) => void;
  readonly redactPending?: boolean;
}): JSX.Element {
  const payload = (): Readonly<Record<string, unknown>> => payloadOf(props.event);
  const body = (): string => {
    const value = payload()["body"];
    return typeof value === "string" ? value : "";
  };
  const toolCalls = (): ToolCallDetail[] => parseToolCalls(payload()["tool_calls"]);
  const toolSummary = (): string => {
    const raw = payload()["tool_summary"];
    if (typeof raw === "string" && raw.length > 0) return raw;
    const calls = toolCalls();
    return `${String(calls.length)} tool ${calls.length === 1 ? "call" : "calls"}`;
  };
  const canRedact = (): boolean => props.onRedact !== undefined && props.event.kind !== "redaction_applied";
  return (
    <div class="flex flex-col gap-xs">
      <Switch fallback={<Notice>{props.event.kind.replaceAll("_", " ")} · {authorLabel(props.event, props.userNames)}</Notice>}>
      <Match when={props.event.kind === "message" || props.event.kind === "held_draft" || props.event.kind === "thread_summary"}>
        <article class="flex flex-col gap-xs" aria-label={authorLabel(props.event, props.userNames)}>
          <TurnHeader
            label={authorLabel(props.event, props.userNames)}
            at={props.event.occurred_at}
            status={props.event.kind === "held_draft" ? <span class="font-mono text-mono-xs text-amber-ink">held draft</span> : undefined}
          />
          <Show when={props.lens === "trace"}>
            <p class="font-mono text-mono-xs tabular-nums text-ink-secondary">
              seq #{String(props.event.seq)} · kind:{props.event.kind}
              {props.event.source_run_id ? ` · run:${props.event.source_run_id.slice(0, 8)}` : ""}
              {props.event.source_turn_id ? ` · turn:${props.event.source_turn_id}` : ""}
            </p>
          </Show>
          <Show when={props.lens !== "skim" && toolCalls().length > 0}>
            <CollapsibleTools tools={toolCalls()} summary={toolSummary()} defaultOpen={props.lens === "trace"} />
          </Show>
          <Show
            when={props.lens !== "skim"}
            fallback={<p class="text-body-sm text-on-surface/90">{skimPreview(body())}</p>}
          >
            <div class="md-body text-body-md text-on-surface/90">
              <Markdown source={body()} blockKey={props.rowKey} />
            </div>
          </Show>
        </article>
      </Match>
      <Match when={props.event.kind === "switch_receipt"}>
        <SwitchSeam event={props.event} />
      </Match>
      <Match when={props.event.kind === "plan_updated"}>
        <PlanNotice event={props.event} {...(props.userNames === undefined ? {} : { userNames: props.userNames })} />
      </Match>
      <Match when={props.event.kind === "redaction_applied"}>
        <Notice>A message was redacted by an administrator.</Notice>
      </Match>
      <Match when={props.event.kind === "driver_changed"}>
        <Notice>Driver changed · revision {fieldText(payload(), "driver_revision", "?")}</Notice>
      </Match>
      <Match when={props.event.kind === "relay_state"}>
        <Notice>
          Relay {fieldText(payload(), "state", "updated")}
          {fieldText(payload(), "invited_display_name") !== "" ? ` · invited ${fieldText(payload(), "invited_display_name")}` : ""}
          {fieldText(payload(), "body") !== "" ? ` · ${fieldText(payload(), "body")}` : ""}
        </Notice>
      </Match>
      <Match when={props.event.kind === "approval_state"}>
        <Notice accent={fieldText(payload(), "status") === "pending" ? "amber" : "default"}>
          <span
            class={[
              "size-1.5 rounded-full",
              fieldText(payload(), "status") === "pending" ? "bg-amber jewel-amber" : "bg-emerald",
            ]}
            aria-hidden="true"
          />
          Tool approval {fieldText(payload(), "status", "updated")} · turn {fieldText(payload(), "turn_id", "?").slice(0, 16)}
        </Notice>
      </Match>
      </Switch>
      <Show when={canRedact()}>
        <div class="flex justify-end">
          <button
            type="button"
            aria-label={props.redactPending === true ? `Redacting event #${String(props.event.seq)}` : `Redact event #${String(props.event.seq)}`}
            disabled={props.redactPending === true}
            class="rounded-xs px-xs py-0.5 font-mono text-mono-xs text-ink-secondary transition-colors duration-spring ease-spring hover:text-rose disabled:opacity-60"
            onClick={() => props.onRedact?.(props.event.seq)}
          >
            {props.redactPending === true ? "Redacting…" : "Redact"}
          </button>
        </div>
      </Show>
    </div>
  );
}

function StreamRow(props: { readonly text: string; readonly rowKey: string; readonly incomplete: boolean; readonly agentProfile?: string | null }): JSX.Element {
  const blocks = createStreamingBlocks(() => props.text, `row-stream:${untrack(() => props.rowKey)}`);
  const label = (): string => (props.agentProfile ? `Agent · ${profileLabel(props.agentProfile)}` : "Agent");
  return (
    <article class="relative flex flex-col gap-md rounded py-sm pl-lg streaming-glow" aria-label="Agent turn, streaming" aria-busy="true">
      <div class="absolute inset-y-1 left-0 w-0.5 rounded-full bg-primary jewel-sapphire breathe-pulse" aria-hidden="true" />
      <TurnHeader
        label={label()}
        status={
          <span class="font-mono text-mono-xs text-primary">
            {props.incomplete ? "Stream interrupted · tentative text is incomplete until the final message" : "Streaming live · tentative"}
          </span>
        }
      />
      <div class="md-body text-body-md text-on-surface/90">
        <Blocks tokens={blocks().stable} blockKey={`${props.rowKey}:s`} />
        <Blocks tokens={blocks().tail} blockKey={`${props.rowKey}:t`} />
      </div>
    </article>
  );
}

function PendingRow(props: { readonly model: Extract<RowModel, { kind: "pending" }> }): JSX.Element {
  const status = (): string => {
    const command = props.model.command;
    if (command.status === "rejected") return `Not sent · ${command.reason ?? "rejected"}`;
    return command.status === "unknown" ? "No receipt · delivery unknown, retry from the composer" : "Sending…";
  };
  const rejected = (): boolean => props.model.command.status === "rejected";
  return (
    <article class={["flex flex-col gap-xs", { "opacity-70": !rejected() }]} aria-label="Your message">
      <TurnHeader
        label="You"
        status={
          <span class={["font-mono text-mono-xs", rejected() ? "text-rose" : "text-ink-secondary"]} role={rejected() ? "alert" : "status"}>
            {status()}
          </span>
        }
      />
      <p class="whitespace-pre-wrap text-body-md text-on-surface/90">{props.model.command.body}</p>
    </article>
  );
}

/** One timeline row; every reactive read is scoped to this row's own key. */
export function RowBody(props: {
  readonly model: RowModel;
  readonly streamText: string | undefined;
  readonly rowKey: string;
  readonly lens?: string;
  readonly userNames?: UserNameLookup;
  readonly streamProfile?: string | null;
  readonly onRedact?: (seq: number) => void;
  readonly redactPending?: boolean;
}): JSX.Element {
  return (
    <Switch>
      <Match when={props.model.kind === "event" ? props.model : undefined}>
        {(model) => (
          <EventRow
            event={model().event}
            rowKey={props.rowKey}
            lens={props.lens ?? "focused"}
            {...(props.userNames === undefined ? {} : { userNames: props.userNames })}
            {...(props.onRedact === undefined ? {} : { onRedact: props.onRedact })}
            {...(props.redactPending === undefined ? {} : { redactPending: props.redactPending })}
          />
        )}
      </Match>
      <Match when={props.model.kind === "tombstone"}>
        <Notice>Content quarantined · seq {String(props.model.kind === "tombstone" ? props.model.seq : 0)}</Notice>
      </Match>
      <Match when={props.model.kind === "stream"}>
        <StreamRow
          text={props.streamText ?? ""}
          rowKey={props.rowKey}
          incomplete={props.model.kind === "stream" && props.model.incomplete}
          {...(props.streamProfile === undefined ? {} : { agentProfile: props.streamProfile })}
        />
      </Match>
      <Match when={props.model.kind === "pending" ? props.model : undefined}>{(model) => <PendingRow model={model()} />}</Match>
    </Switch>
  );
}

/** Estimates per event (the virtualizer asks again on every measurement rebuild; events are immutable). */
const eventEstimates = new WeakMap<RoomEvent, number>();

export function estimateRowSize(model: RowModel | undefined): number {
  if (model === undefined) return 96;
  if (model.kind === "tombstone" || model.kind === "pending") return 72;
  if (model.kind === "stream") return 160;
  let estimate = eventEstimates.get(model.event);
  if (estimate === undefined) {
    estimate = estimateEventSize(model.event);
    eventEstimates.set(model.event, estimate);
  }
  return estimate;
}

function estimateEventSize(event: RoomEvent): number {
  if (event.kind !== "message" && event.kind !== "held_draft" && event.kind !== "thread_summary") return 52;
  const body = payloadOf(event)["body"];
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
