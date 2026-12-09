import type { JSX } from "@solidjs/web";
import { createMemo, For, Show } from "solid-js";
import { Tabs, TabsPanel, UnderlineTabList } from "../primitives/tabs.tsx";
import type { CommandEntry } from "../lib/workroom-channel.ts";
import { diffFences, parseUnifiedDiff, type DiffFile } from "./diff.ts";
import { authorLabel, fieldText, profileLabel } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";

function DiffCard(props: { readonly file: DiffFile; readonly oid: string | null }): JSX.Element {
  return (
    <div class="overflow-hidden rounded bg-code-well milled-bevel dual-shadow">
      <div class="flex items-center justify-between gap-sm border-b border-hairline bg-surface-float/60 px-md py-sm">
        <span class="truncate font-mono text-mono-xs text-on-surface">{props.file.path}</span>
        <span class="shrink-0 font-mono text-mono-xs tabular-nums">
          <span class="text-emerald">+{props.file.added}</span> <span class="text-rose">−{props.file.removed}</span>
        </span>
      </div>
      <Show when={props.oid}>
        {(oid) => (
          <div class="flex justify-end border-b border-hairline bg-surface/50 px-md py-xs font-mono text-mono-xs tabular-nums text-emerald">OID {oid()}</div>
        )}
      </Show>
      <div class="overflow-x-auto font-mono text-mono-xs leading-5 tabular-nums">
        <div class="min-w-max">
          <For each={props.file.lines}>
            {(line) => (
              <div
                class={[
                  "grid grid-cols-[32px_32px_1fr] px-sm",
                  { "bg-emerald-tint text-emerald": line.kind === "add", "bg-rose-tint text-rose": line.kind === "remove", "text-ink-secondary": line.kind === "context" || line.kind === "hunk" },
                ]}
              >
                <span class="select-none pr-sm text-right">{line.oldNo ?? ""}</span>
                <span class="select-none pr-sm text-right">{line.newNo ?? ""}</span>
                <span class="whitespace-pre">{line.text}</span>
              </div>
            )}
          </For>
        </div>
      </div>
    </div>
  );
}

const TAKEOVER_LABEL: Record<string, string> = {
  superseded: "Takeover applied · the queued automation step was superseded before dispatch.",
  potentially_issued: "Takeover applied · the automation step may already have been sent; awaiting provider readback.",
  unknown_needs_readback: "Takeover applied · whether the automation step was sent is unknown until readback.",
  already_issued: "Takeover applied · the automation step had already been sent.",
  aborted_before_send: "Takeover applied · the automation step was aborted before sending.",
};

export function commandNotice(command: CommandEntry | undefined): string | null {
  if (command === undefined) return null;
  if (command.status === "pending") return "Requesting takeover…";
  if (command.status === "unknown") return "No reply from Control · the takeover may or may not have applied. Retry checks it with the same request.";
  if (command.status === "rejected") return command.reason === "driver_revision_mismatch" ? "Not applied · someone else changed the driver first." : `Not applied · ${command.reason ?? "rejected"}.`;
  return command.outcome === null ? "Driver changed." : (TAKEOVER_LABEL[command.outcome] ?? null);
}

/** Button text for a takeover control: pending disables it, an unknown outcome offers a same-id retry. */
export function takeoverLabel(command: CommandEntry | undefined, idle: string): string {
  if (command?.status === "pending") return "Requesting takeover…";
  return command?.status === "unknown" ? "Retry takeover" : idle;
}

export function Inspector(props: { readonly source: WorkroomSource; readonly userId: string; readonly tab: string; readonly onTab: (tab: string) => void }): JSX.Element {
  const view = (): WorkroomSource["view"] => props.source.view;
  const diffs = createMemo(() => {
    const files: DiffFile[] = [];
    for (const entry of view().entries()) {
      const body = entry.type === "event" ? entry.event.payload["body"] : undefined;
      if (typeof body === "string" && body.includes("```diff")) for (const fence of diffFences(body)) files.push(...parseUnifiedDiff(fence));
    }
    return files.slice(-20);
  });
  const plan = createMemo(() => {
    const value = view().plan();
    const steps = typeof value === "object" && value !== null && "steps" in value && Array.isArray(value.steps) ? value.steps.filter((s): s is string => typeof s === "string") : [];
    const done = typeof value === "object" && value !== null && "done" in value && typeof value.done === "number" ? value.done : 0;
    return { steps, done };
  });
  const oid = createMemo(() => {
    const claim = view().worktreeClaim();
    return typeof claim === "object" && claim !== null && "oid" in claim && typeof claim.oid === "string" ? claim.oid : null;
  });
  const participants = createMemo(() => {
    const seen = new Map<string, string>();
    for (const entry of view().entries()) {
      if (entry.type === "event" && entry.event.author_kind !== "system") seen.set(authorLabel(entry.event), entry.event.author_kind);
    }
    return [...seen.entries()].slice(-12);
  });
  const receipts = createMemo(() =>
    view()
      .entries()
      .flatMap((entry) => (entry.type === "event" && entry.event.kind === "switch_receipt" ? [entry.event.payload] : []))
      .slice(-5),
  );
  const takeover = createMemo(() => view().commands().findLast((c) => c.kind === "take_driver" || c.kind === "pause_takeover"));
  const isDriver = (): boolean => view().driver()?.driver_user_id === props.userId;
  const tabs = createMemo(() => [
    { value: "plan", label: "Plan" },
    { value: "diff", label: `Diff (${String(diffs().length)})` },
    { value: "participants", label: "Participants" },
    { value: "memory", label: "Memory" },
  ]);

  return (
    <aside aria-label="Context inspector" class="frosted-xl flex h-full min-w-0 flex-col bg-rail/90">
      <Tabs value={props.tab} onValueChange={(value: string | null) => value !== null && props.onTab(value)} class="flex min-h-0 flex-1 flex-col">
        <div class="flex min-h-[56px] items-end border-b border-hairline bg-surface/60 px-lg">
          <UnderlineTabList label="Inspector sections" items={tabs()} />
        </div>
        <div class="min-h-0 flex-1 overflow-y-auto">
          <TabsPanel value="plan" class="p-lg">
            <div class="flex flex-col gap-sm rounded bg-surface-float p-md milled-bevel">
              <h2 class="text-label-sm font-semibold text-on-surface">Execution plan</h2>
              <Show when={plan().steps.length > 0} fallback={<p class="text-body-sm text-ink-secondary">No plan has been published in this workroom.</p>}>
                <ol class="flex flex-col gap-xs text-body-sm text-ink-secondary">
                  <For each={plan().steps}>
                    {(step, i) => (
                      <li class="flex gap-sm">
                        <span class={["font-mono text-mono-xs tabular-nums", i() < plan().done ? "text-emerald" : "text-ink-secondary"]}>{String(i() + 1).padStart(2, "0")}</span>
                        <span class={{ "text-on-surface": i() >= plan().done }}>{step}</span>
                      </li>
                    )}
                  </For>
                </ol>
              </Show>
            </div>
          </TabsPanel>
          <TabsPanel value="diff" class="flex flex-col gap-md p-lg">
            <Show when={diffs().length > 0} fallback={<p class="text-body-sm text-ink-secondary">No diffs in the loaded part of the timeline.</p>}>
              <For each={diffs()}>{(file) => <DiffCard file={file} oid={oid()} />}</For>
            </Show>
          </TabsPanel>
          <TabsPanel value="participants" class="flex flex-col gap-md p-lg">
            <div class="flex flex-col gap-sm rounded bg-surface-float p-md text-body-sm milled-bevel">
              <For each={participants()}>
                {([label, kind]) => (
                  <div class="flex items-baseline justify-between gap-sm">
                    <span class="font-medium text-on-surface">{label}</span>
                    <span class="font-mono text-mono-xs text-ink-secondary">{kind === "agent" ? "Agent" : "Human"}</span>
                  </div>
                )}
              </For>
              <div class="flex items-baseline justify-between gap-sm border-t border-hairline pt-sm">
                <span class="text-ink-secondary">Driver</span>
                <span class="font-mono text-mono-xs tabular-nums text-on-surface">
                  {view().driver()?.driver_user_id ?? "none"} · rev {String(view().driver()?.driver_revision ?? 0)}
                </span>
              </div>
            </div>
            {/* An unknown takeover keeps its same-id retry even when a snapshot already shows this user driving. */}
            <Show when={!isDriver() || takeover()?.status === "unknown"}>
              <button
                type="button"
                class="inline-flex min-h-9 items-center justify-center rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary disabled:opacity-60"
                disabled={takeover()?.status === "pending"}
                aria-describedby="take-driver-status"
                onClick={() => {
                  const current = takeover();
                  if (current?.status === "unknown") props.source.send(current.kind, current.payload, current.clientMsgId);
                  else {
                    props.source.send("take_driver", {
                      expected_driver_user_id: view().driver()?.driver_user_id ?? null,
                      expected_driver_revision: view().driver()?.driver_revision ?? 0,
                    });
                  }
                }}
              >
                {takeoverLabel(takeover(), "Take Driver")}
              </button>
            </Show>
            <p id="take-driver-status" role="status" class={["text-body-sm", takeover()?.status === "rejected" ? "text-rose" : "text-ink-secondary"]}>
              {commandNotice(takeover()) ?? ""}
            </p>
          </TabsPanel>
          <TabsPanel value="memory" class="p-lg">
            <div class="flex flex-col gap-sm rounded bg-surface-float p-md text-body-sm text-ink-secondary milled-bevel">
              <For each={receipts()} fallback={<p>No fidelity receipts in the loaded part of the timeline.</p>}>
                {(payload) => (
                  <p>
                    Fidelity receipt · {profileLabel(fieldText(payload, "from_profile"))} → {profileLabel(fieldText(payload, "to_profile"))} · {fieldText(payload, "turns_converted", "?")}/
                    {fieldText(payload, "turns_total", "?")} turns
                  </p>
                )}
              </For>
            </div>
          </TabsPanel>
        </div>
      </Tabs>
      <div class="frosted-md flex items-center justify-between gap-md border-t border-hairline bg-surface/80 px-lg py-md">
        <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
          {String(diffs().length)} {diffs().length === 1 ? "file" : "files"} changed · {String(view().keys().length)} rows loaded
        </span>
      </div>
    </aside>
  );
}
