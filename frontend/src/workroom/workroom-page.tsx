import type { JSX } from "@solidjs/web";
import { useSearchParams } from "@solidjs/router";
import { createMemo, createSignal, onSettled, Show, untrack, useContext } from "solid-js";
import type { OwnedInstanceSummary, RelayTransferPreview, Teammate } from "../lib/portal-schemas.ts";
import type { ActiveRunProjection, PendingApprovalProjection } from "../lib/wire-schemas.ts";
import { Popover, PopoverSurface, PopoverTrigger, createPopoverController } from "../primitives/popover.tsx";
import { Segmented } from "../primitives/tabs.tsx";
import { InspectorSplitter, SPRING_RESET_MS } from "../shell/splitter.tsx";
import { INSPECTOR_DEFAULT, ShellContext } from "../shell/shell-state.ts";
import { Composer } from "./composer.tsx";
import { extractFidelityReceipt, RelayDialog, SwitchAgentDialog } from "./dialogs.tsx";
import { Inspector, commandNotice, takeoverLabel } from "./inspector.tsx";
import { profileLabel } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";
import { Timeline } from "./timeline.tsx";

const LENSES = [
  { value: "focused", label: "Focused" },
  { value: "trace", label: "Trace" },
  { value: "skim", label: "Skim" },
] as const;
type Lens = (typeof LENSES)[number]["value"];

const MODE_LABEL = { co_working: "Co-working", gdd_auto: "GDD Auto", pr_review_auto: "PR Review Auto" } as const;

export interface WorkroomMeta {
  readonly repo: string;
  readonly reference: string;
  readonly title: string;
  readonly hostHostname?: string | null;
  readonly teammates?: readonly Teammate[];
  readonly ownedInstances?: readonly OwnedInstanceSummary[];
  readonly relayTransfers?: readonly RelayTransferPreview[];
  readonly gddStageSubjectOid?: string | null;
  readonly activeRuns?: readonly ActiveRunProjection[];
  readonly pendingApprovals?: readonly PendingApprovalProjection[];
  readonly onRelayConsented?: () => void;
}

export function WorkroomPage(props: { readonly source: WorkroomSource; readonly meta: WorkroomMeta; readonly userId: string }): JSX.Element {
  const shell = useContext(ShellContext);
  const source = untrack(() => props.source);
  const [search, setSearch] = useSearchParams();
  const lens = (): Lens => {
    const value = search["lens"];
    return value === "trace" || value === "skim" ? value : "focused";
  };
  const tab = (): string => (typeof search["tab"] === "string" ? search["tab"] : "diff");
  const [springing, setSpringing] = createSignal(false);
  const [modeOpen, setModeOpen] = createSignal(false);
  const modePopover = createPopoverController();
  let springTimer: number | undefined;
  onSettled(() => () => window.clearTimeout(springTimer));
  const driver = source.view.driver;
  const auto = createMemo(() => {
    const mode = driver()?.execution_mode;
    return mode === "gdd_auto" || mode === "pr_review_auto";
  });
  const pause = createMemo(() => source.view.commands().findLast((command) => command.kind === "pause_takeover"));
  const streamingActive = createMemo(() => source.view.activeTurnCount() > 0);
  const latestReceipt = createMemo(() => {
    const entries = source.view.entries();
    for (let i = entries.length - 1; i >= 0; i -= 1) {
      const entry = entries[i];
      if (entry?.type === "event" && entry.event.kind === "switch_receipt") return extractFidelityReceipt(entry.event.payload);
    }
    return null;
  });
  const isDriver = (): boolean => driver()?.driver_user_id === props.userId;
  const claim = createMemo(() => {
    const value = source.view.worktreeClaim();
    if (typeof value !== "object" || value === null) return null;
    const rec = value as Record<string, unknown>;
    const ownerRunId = typeof rec["owner_run_id"] === "string" ? rec["owner_run_id"] : null;
    const holder =
      typeof rec["owner_agent_profile"] === "string"
        ? rec["owner_agent_profile"]
        : typeof rec["holder_profile"] === "string"
          ? rec["holder_profile"]
          : null;
    const diffBranch = source.view.diff()?.branch ?? (typeof rec["branch"] === "string" ? rec["branch"] : null);
    const frozenOid =
      source.view.gddStage()?.subject_commit_oid ??
      props.meta.gddStageSubjectOid ??
      (typeof rec["oid"] === "string" ? rec["oid"] : null);
    if (ownerRunId === null && holder === null) return null;
    const ref = diffBranch !== null && frozenOid !== null ? ` · ${diffBranch}@${frozenOid.slice(0, 8)}` : diffBranch !== null ? ` · ${diffBranch}` : "";
    return { ownerRunId, holder, ref };
  });
  const gddStage = source.view.gddStage;

  const springReset = (): void => {
    setSpringing(true);
    shell.setInspectorOpen(true);
    shell.setInspectorWidth(INSPECTOR_DEFAULT);
    window.clearTimeout(springTimer);
    springTimer = window.setTimeout(() => setSpringing(false), SPRING_RESET_MS);
  };

  return (
    <div class="flex min-w-0 flex-1">
      <main class="relative flex min-w-[520px] flex-1 flex-col bg-surface/60">
        <header class="frosted-md z-10 flex min-h-[56px] min-w-0 items-center justify-between gap-md overflow-hidden border-b border-hairline bg-surface/80 px-lg">
          <div class="flex min-w-0 items-baseline gap-sm">
            <span class="shrink-0 font-mono text-mono-sm tabular-nums text-ink-secondary">
              {props.meta.repo} / {props.meta.reference}
            </span>
            <span class="text-ink-muted" aria-hidden="true">
              /
            </span>
            <h1 class="truncate text-title-md text-on-surface">{props.meta.title}</h1>
          </div>
          <div class="flex shrink-0 items-center gap-xs">
            <Segmented label="Reading lens" items={LENSES} value={lens()} onChange={(value) => setSearch({ lens: value === "focused" ? undefined : value })} />
            <Popover controller={modePopover} open={modeOpen()} onOpenChange={setModeOpen}>
              <PopoverTrigger
                class={[
                  "inline-flex min-h-9 items-center gap-xs rounded-sm bg-surface-float px-sm text-label-sm milled-bevel hover:text-primary",
                  auto() ? "text-amber-ink" : "text-on-surface",
                ]}
                aria-label={`Execution mode: ${MODE_LABEL[driver()?.execution_mode ?? "co_working"]}`}
              >
                <span class={["size-1.5 rounded-full", auto() ? "bg-amber jewel-amber" : "bg-primary jewel-sapphire breathe-pulse"]} aria-hidden="true" />
                {MODE_LABEL[driver()?.execution_mode ?? "co_working"]}
                <span class="text-ink-secondary" aria-hidden="true">▾</span>
              </PopoverTrigger>
              <PopoverSurface align="end" class="w-72">
                <div class="flex flex-col gap-xs">
                  <p class="text-label-xs uppercase text-ink-secondary">Execution Mode &amp; Autonomy</p>
                  <div class="flex flex-col gap-xs text-body-sm">
                    <div class="flex items-center justify-between rounded-xs bg-surface px-sm py-xs">
                      <span class="font-medium text-on-surface">Co-working</span>
                      <span class="font-mono text-mono-xs text-emerald">{auto() ? "available" : "active"}</span>
                    </div>
                    <div class="flex items-center justify-between rounded-xs bg-surface px-sm py-xs">
                      <span class="text-on-surface">GDD Auto</span>
                      <span class="font-mono text-mono-xs text-ink-secondary">
                        {driver()?.execution_mode === "gdd_auto"
                          ? gddStage()
                            ? `${gddStage()?.stage ?? ""} (${gddStage()?.state ?? ""})`
                            : "active"
                          : "Goal 0017"}
                      </span>
                    </div>
                    <div class="flex items-center justify-between rounded-xs bg-surface px-sm py-xs">
                      <span class="text-on-surface">PR Review Auto</span>
                      <span class="font-mono text-mono-xs text-ink-secondary">
                        {driver()?.execution_mode === "pr_review_auto" ? "active" : "Goal 0017"}
                      </span>
                    </div>
                  </div>
                  <p class="pt-xs text-label-xs text-ink-secondary">
                    Mode 2/3 autonomous dispatch activates once Goal 0017 endpoints are mounted; Pause &amp; Take Over is live now.
                  </p>
                </div>
              </PopoverSurface>
            </Popover>
            {/* An unknown takeover keeps its same-id retry even once the mode has left automation. */}
            <Show when={auto() || pause()?.status === "unknown"}>
              <button
                type="button"
                class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary disabled:opacity-60"
                disabled={pause()?.status === "pending"}
                onClick={() => {
                  const current = pause();
                  // A takeover without a receipt is retried under its original id and payload (read back, never applied twice).
                  if (current?.status === "unknown") source.send(current.kind, current.payload, current.clientMsgId);
                  else {
                    source.send("pause_takeover", {
                      expected_driver_revision: driver()?.driver_revision ?? 0,
                      expected_mode_generation: driver()?.mode_generation ?? 0,
                    });
                  }
                }}
              >
                {takeoverLabel(pause(), "Pause & Take Over")}
              </button>
            </Show>
            <SwitchAgentDialog
              source={source}
              currentProfile={claim()?.holder ?? null}
              ownerRunId={claim()?.ownerRunId ?? null}
              isDriver={isDriver()}
              latestReceipt={latestReceipt()}
            />
            <RelayDialog
              source={source}
              hostHostname={props.meta.hostHostname ?? null}
              teammates={props.meta.teammates ?? []}
              ownedInstances={props.meta.ownedInstances ?? []}
              transfers={props.meta.relayTransfers ?? []}
              isDriver={isDriver()}
              {...(props.meta.onRelayConsented === undefined ? {} : { onConsented: props.meta.onRelayConsented })}
            />
          </div>
        </header>
        <Show when={pause() !== undefined && pause()?.status !== "pending"}>
          <p role="status" class={["border-b border-hairline px-xl py-xs text-label-sm", pause()?.status === "rejected" ? "bg-rose-tint text-rose" : "bg-amber-tint/70 text-on-surface"]}>
            {commandNotice(pause())}
          </p>
        </Show>
        <Show when={claim()}>
          {(lock) => (
            <div class="flex min-h-8 items-center justify-between gap-lg border-b border-hairline bg-amber-tint/70 px-xl">
              <span class="text-label-sm text-ink-secondary">
                Connection · <span class="font-medium text-on-surface">{source.state()}</span>
              </span>
              <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
                Writer lock: <span class="text-primary">{lock().holder ? profileLabel(lock().holder) : `run ${lock().ownerRunId?.slice(0, 8) ?? ""}`}</span>
                {lock().ref}
              </span>
            </div>
          )}
        </Show>
        <Timeline source={source} scrollKey={`workroom:${source.workroomId}`} lens={lens()} />
        <Composer
          workroomId={source.workroomId}
          target={profileLabel(claim()?.holder ?? "codex")}
          streamingActive={streamingActive()}
          confirmedLive={source.state() === "live"}
          onSend={(body, clientMsgId) => source.send("post_message", { body }, clientMsgId)}
          restore={(clientMsgId, body) => {
            source.channel.restoreCommand("post_message", clientMsgId, { body });
            source.view.sync();
          }}
          command={(clientMsgId) => source.view.commands().find((command) => command.clientMsgId === clientMsgId)}
        />
      </main>
      <InspectorSplitter onSpringReset={springReset} />
      <div
        class={["shrink-0 overflow-hidden", { "transition-[width] duration-spring ease-spring": springing() }]}
        style={{ width: shell.inspectorOpen() ? `${String(shell.inspectorWidth())}px` : "0px" }}
        inert={!shell.inspectorOpen()}
      >
        <div class="h-full" style={{ width: `${String(shell.inspectorWidth())}px` }}>
          <Inspector
            source={source}
            userId={props.userId}
            tab={tab()}
            onTab={(next) => setSearch({ tab: next })}
            hostHostname={props.meta.hostHostname ?? null}
            gddStageSubjectOid={props.meta.gddStageSubjectOid ?? null}
            overviewActiveRuns={props.meta.activeRuns ?? []}
            overviewPendingApprovals={props.meta.pendingApprovals ?? []}
          />
        </div>
      </div>
    </div>
  );
}
