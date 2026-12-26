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
import { BindWorktreeDialog, RelayDialog, SwitchAgentDialog } from "./dialogs.tsx";
import { Inspector, commandNotice, takeoverLabel } from "./inspector.tsx";
import { profileLabel, resolveUserName, type UserNameLookup } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";
import { Timeline } from "./timeline.tsx";

const LENSES = [
  { value: "focused", label: "Focused" },
  { value: "trace", label: "Trace" },
  { value: "skim", label: "Skim" },
] as const;
type Lens = (typeof LENSES)[number]["value"];

const MODE_LABEL = { interactive: "Co-working", gdd: "GDD Auto", trigger: "PR Review Auto" } as const;

export interface WorkroomMeta {
  readonly taskId?: string | null;
  readonly repo: string;
  readonly reference: string;
  readonly title: string;
  readonly hostHostname?: string | null;
  readonly hostInstanceId?: string | null;
  readonly boundWorktreePath?: string | null;
  readonly teammates?: readonly Teammate[];
  readonly ownedInstances?: readonly OwnedInstanceSummary[];
  readonly relayTransfers?: readonly RelayTransferPreview[];
  readonly gddStageSubjectOid?: string | null;
  readonly activeRuns?: readonly ActiveRunProjection[];
  readonly pendingApprovals?: readonly PendingApprovalProjection[];
  readonly currentUserName?: string | null;
  readonly driverUserId?: string | null;
  readonly driverName?: string | null;
  readonly onRelayConsented?: () => void;
  readonly onBound?: () => void;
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
    return mode === "gdd" || mode === "trigger";
  });
  const pause = createMemo(() => source.view.commands().findLast((command) => command.kind === "pause_takeover"));
  const streamingActive = createMemo(() => source.view.activeTurnCount() > 0);
  const latestReceipt = source.view.latestSwitchReceipt;
  const isDriver = (): boolean => driver()?.driver_user_id === props.userId;
  const taskId = (): string | null => source.taskId ?? props.meta.taskId ?? null;
  const claim = createMemo(() => {
    const value = source.view.worktreeClaim();
    if (value === null) return null;
    const ownerRunId = value.owner_run_id;
    const runs = source.view.activeRuns() ?? props.meta.activeRuns ?? [];
    const ownerRun = ownerRunId === null ? undefined : runs.find((run) => run.run_id === ownerRunId);
    const holder = ownerRun?.agent_profile ?? null;
    if (ownerRunId === null && holder === null) return null;
    const diffBranch = source.view.diff()?.branch ?? null;
    const headOid =
      source.view.gddStage()?.subject_commit_oid ??
      props.meta.gddStageSubjectOid ??
      source.view.diff()?.head ??
      null;
    const ref = diffBranch !== null && headOid !== null ? ` · ${diffBranch}@${headOid.slice(0, 7)}` : diffBranch !== null ? ` · ${diffBranch}` : "";
    return { ownerRunId, holder, ref };
  });
  const userNames = createMemo<UserNameLookup>(
    () => {
      const map = new Map<string, string>();
      for (const member of props.meta.teammates ?? []) {
        if (member.display_name.trim() !== "") map.set(member.id, member.display_name);
      }
      if (props.meta.driverUserId && props.meta.driverName && props.meta.driverName.trim() !== "") {
        map.set(props.meta.driverUserId, props.meta.driverName);
      }
      const selfName = props.meta.currentUserName ?? null;
      if (selfName !== null && selfName.trim() !== "") map.set(props.userId, selfName);
      return map;
    },
    {
      equals: (prev, next) => {
        if (prev.size !== next.size) return false;
        for (const [k, v] of next) {
          if (prev.get(k) !== v) return false;
        }
        return true;
      },
    },
  );
  const latestRelay = createMemo(() => {
    const entries = source.view.entries();
    for (let i = entries.length - 1; i >= 0; i -= 1) {
      const entry = entries[i];
      if (entry?.type === "event" && entry.event.kind === "relay_state") {
        const payload = entry.event.payload;
        const invited = payload.invited_display_name ?? null;
        const fromName = resolveUserName(entry.event.author_user_id, userNames());
        return { fromName, invited, state: payload.state };
      }
    }
    return null;
  });
  const showTelemetryRibbon = createMemo(() => claim() !== null || latestRelay() !== null || (props.meta.hostHostname ?? null) !== null);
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
                  "inline-flex h-7 items-center gap-xs rounded-sm bg-surface-float px-sm py-xs text-label-sm milled-bevel transition-colors duration-spring ease-spring hover:border-primary/40 hover:text-primary",
                  auto() ? "text-amber-ink" : "text-on-surface",
                ]}
                aria-label={`Execution mode: ${MODE_LABEL[driver()?.execution_mode ?? "interactive"]}`}
              >
                <span class={["size-1.5 rounded-full", auto() ? "bg-amber jewel-amber" : "bg-primary jewel-sapphire breathe-pulse"]} aria-hidden="true" />
                {MODE_LABEL[driver()?.execution_mode ?? "interactive"]}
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
                        {driver()?.execution_mode === "gdd"
                          ? gddStage()
                            ? `${gddStage()?.stage ?? ""} (${gddStage()?.state ?? ""})`
                            : "active"
                          : "idle"}
                      </span>
                    </div>
                    <div class="flex items-center justify-between rounded-xs bg-surface px-sm py-xs">
                      <span class="text-on-surface">PR Review Auto</span>
                      <span class="font-mono text-mono-xs text-ink-secondary">
                        {driver()?.execution_mode === "trigger" ? "active" : "idle"}
                      </span>
                    </div>
                  </div>
                  <p class="pt-xs text-label-xs text-ink-secondary">
                    Autonomous GDD and PR review runs can be interrupted at any time with Pause &amp; Take Over.
                  </p>
                </div>
              </PopoverSurface>
            </Popover>
            {/* An unknown takeover keeps its same-id retry even once the mode has left automation. */}
            <Show when={auto() || pause()?.status === "unknown"}>
              <button
                type="button"
                class="inline-flex h-7 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary disabled:opacity-60"
                disabled={pause()?.status === "pending"}
                onClick={() => {
                  const current = pause();
                  // A takeover without a receipt is retried under its original id and payload (read back, never applied twice).
                  if (current?.status === "unknown") source.send(current.kind, current.payload, current.clientMsgId);
                  else {
                    const boundTask = taskId();
                    source.send("pause_takeover", {
                      ...(boundTask === null ? {} : { task_id: boundTask }),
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
              taskId={taskId()}
              currentProfile={claim()?.holder ?? null}
              ownerRunId={claim()?.ownerRunId ?? null}
              isDriver={isDriver()}
              latestReceipt={latestReceipt()}
            />
            <Show when={taskId() !== null && props.meta.hostInstanceId === null}>
              <BindWorktreeDialog
                taskId={taskId()}
                driverRevision={driver()?.driver_revision ?? 1}
                isDriver={isDriver()}
                ownedInstances={props.meta.ownedInstances ?? []}
                {...(props.meta.onBound === undefined ? {} : { onBound: props.meta.onBound })}
              />
            </Show>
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
        <Show when={showTelemetryRibbon()}>
          <div class="flex min-h-8 items-center justify-between gap-lg border-b border-hairline bg-amber-tint/70 px-xl">
            <span class="truncate text-label-sm text-ink-secondary">
              <Show
                when={latestRelay()}
                fallback={
                  <>
                    Host worktree ·{" "}
                    <span class="font-mono text-mono-xs text-on-surface">{props.meta.hostHostname ?? "local daemon"}</span>
                    <Show when={props.meta.boundWorktreePath}>
                      {(path) => <span class="font-mono text-mono-xs text-ink-secondary"> · {path()}</span>}
                    </Show>
                    <span> · {source.state() === "live" ? "worktree intact" : `connection ${source.state()}`}</span>
                  </>
                }
              >
                {(relay) => (
                  <>
                    In-place relay ·{" "}
                    <span class="font-medium text-on-surface">
                      {relay().fromName}
                      {relay().invited !== null ? ` → ${relay().invited}` : ""}
                    </span>
                    <Show when={props.meta.hostHostname}>
                      {(host) => (
                        <>
                          {" "}
                          (<span class="font-mono text-mono-xs text-on-surface">{host()}</span> · worktree intact)
                        </>
                      )}
                    </Show>
                  </>
                )}
              </Show>
            </span>
            <span class="shrink-0 font-mono text-mono-xs tabular-nums text-ink-secondary">
              <Show
                when={claim()}
                fallback={
                  <>
                    Connection · <span class="text-on-surface">{source.state()}</span>
                  </>
                }
              >
                {(lock) => (
                  <>
                    Writer lock:{" "}
                    <span class="text-primary">{lock().holder ? profileLabel(lock().holder) : `run ${lock().ownerRunId?.slice(0, 8) ?? ""}`}</span>
                    {lock().ref}
                  </>
                )}
              </Show>
            </span>
          </div>
        </Show>
        <Timeline
          source={source}
          scrollKey={`workroom:${source.workroomId}`}
          lens={lens()}
          userNames={userNames()}
          streamProfile={claim()?.holder ?? null}
        />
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
            taskId={taskId()}
            userId={props.userId}
            tab={tab()}
            onTab={(next) => setSearch({ tab: next })}
            hostHostname={props.meta.hostHostname ?? null}
            gddStageSubjectOid={props.meta.gddStageSubjectOid ?? null}
            overviewActiveRuns={props.meta.activeRuns ?? []}
            overviewPendingApprovals={props.meta.pendingApprovals ?? []}
            userNames={userNames()}
          />
        </div>
      </div>
    </div>
  );
}
