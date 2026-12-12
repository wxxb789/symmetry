import type { JSX } from "@solidjs/web";
import { createMemo, createSignal, For, Show, untrack } from "solid-js";
import { createVirtualList } from "../lib/virtualizer.ts";
import type { ActiveRunProjection, PendingApprovalProjection, PlanItem } from "../lib/wire-schemas.ts";
import type { CommandEntry } from "../lib/workroom-channel.ts";
import { Tabs, TabsPanel, UnderlineTabList } from "../primitives/tabs.tsx";
import { Icon } from "../shell/icons.tsx";
import { parseUnifiedDiff, type DiffFile, type DiffLine } from "./diff.ts";
import { extractFidelityReceipt } from "./dialogs.tsx";
import { authorLabel, profileLabel, resolveUserName, type UserNameLookup } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";

const DIFF_ROW_HEIGHT = 28;

export function DiffLines(props: { readonly lines: readonly DiffLine[] }): JSX.Element {
  const keys = createMemo(() =>
    props.lines.map((line, i) => `${String(i)}:${line.kind}:${String(line.oldNo ?? "")}:${String(line.newNo ?? "")}`),
  );
  const lineByKey = createMemo(() => {
    const map = new Map<string, DiffLine>();
    const list = props.lines;
    const ks = keys();
    for (let i = 0; i < list.length; i += 1) {
      const k = ks[i];
      const l = list[i];
      if (k !== undefined && l !== undefined) map.set(k, l);
    }
    return map;
  });

  // Virtualize large diff files (> 120 lines) so large live patches never mount thousands of DOM nodes.
  const virtual = createVirtualList({
    keys,
    estimateSize: () => DIFF_ROW_HEIGHT,
    overscan: 12,
  });

  return (
    <Show
      when={props.lines.length > 120}
      fallback={
        <div class="min-w-max">
          <For each={props.lines}>
            {(line) => (
              <div
                class={[
                  "grid h-7 grid-cols-[32px_32px_1fr] items-center px-sm",
                  {
                    "bg-emerald-tint text-emerald": line.kind === "add",
                    "bg-rose-tint text-rose": line.kind === "remove",
                    "text-ink-secondary": line.kind === "context" || line.kind === "hunk",
                  },
                ]}
              >
                <span class="select-none pr-sm text-right">{line.oldNo ?? ""}</span>
                <span class="select-none pr-sm text-right">{line.newNo ?? ""}</span>
                <span class="whitespace-pre">{line.text}</span>
              </div>
            )}
          </For>
        </div>
      }
    >
      <div ref={virtual.scrollRef} class="max-h-72 overflow-auto">
        <div class="relative min-w-max" style={{ height: `${String(virtual.totalSize())}px` }}>
          <div class="absolute inset-x-0 top-0" style={{ transform: `translateY(${String(virtual.offsetTop())}px)` }}>
            <For each={virtual.visibleKeys()}>
              {(k) => {
                const line = (): DiffLine | undefined => lineByKey().get(k);
                return (
                  <Show when={line()}>
                    {(item) => (
                      <div
                        class={[
                          "grid h-7 grid-cols-[32px_32px_1fr] items-center px-sm",
                          {
                            "bg-emerald-tint text-emerald": item().kind === "add",
                            "bg-rose-tint text-rose": item().kind === "remove",
                            "text-ink-secondary": item().kind === "context" || item().kind === "hunk",
                          },
                        ]}
                      >
                        <span class="select-none pr-sm text-right">{item().oldNo ?? ""}</span>
                        <span class="select-none pr-sm text-right">{item().newNo ?? ""}</span>
                        <span class="whitespace-pre">{item().text}</span>
                      </div>
                    )}
                  </Show>
                );
              }}
            </For>
          </div>
        </div>
      </div>
    </Show>
  );
}

function DiffCard(props: {
  readonly file: DiffFile;
  readonly oid: string | null;
  readonly defaultOpen: boolean;
}): JSX.Element {
  const [expanded, setExpanded] = createSignal(untrack(() => props.defaultOpen));
  const firstHunk = (): string | null => props.file.lines.find((line) => line.kind === "hunk")?.text ?? null;
  const bodyLines = (): readonly DiffLine[] => {
    const firstIdx = props.file.lines.findIndex((line) => line.kind === "hunk");
    return firstIdx === 0 ? props.file.lines.slice(1) : props.file.lines;
  };
  return (
    <div class={["overflow-hidden rounded milled-bevel", expanded() ? "bg-code-well dual-shadow" : "bg-surface-float/80"]}>
      <button
        type="button"
        aria-expanded={expanded() ? "true" : "false"}
        class={[
          "flex w-full items-center justify-between gap-sm px-md py-sm text-left transition-colors duration-spring ease-spring hover:bg-surface-float",
          expanded() ? "border-b border-hairline bg-surface-float/60" : "",
        ]}
        onClick={() => setExpanded((prev) => !prev)}
      >
        <span class="truncate font-mono text-mono-xs text-on-surface">{props.file.path}</span>
        <span class="shrink-0 font-mono text-mono-xs tabular-nums">
          <span class="text-emerald">+{props.file.added}</span> <span class="text-rose">−{props.file.removed}</span>
        </span>
      </button>
      <Show when={expanded()}>
        <Show when={firstHunk() !== null || props.oid !== null}>
          <div class="flex items-center justify-between gap-sm border-b border-hairline bg-surface/50 px-md py-xs font-mono text-mono-xs tabular-nums">
            <span class="truncate text-ink-secondary">{firstHunk() ?? "@@ unified diff @@"}</span>
            <Show when={props.oid}>
              {(oid) => (
                <span class="inline-flex shrink-0 items-center gap-xs text-emerald">
                  <Icon name="checkCircle" size={13} />
                  OID {oid().slice(0, 7)}
                </span>
              )}
            </Show>
          </div>
        </Show>
        <div class="overflow-x-auto font-mono text-mono-xs leading-5 tabular-nums">
          <DiffLines lines={bodyLines()} />
        </div>
      </Show>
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

function normalizePlanItems(raw: unknown): readonly PlanItem[] {
  const list = Array.isArray(raw)
    ? raw
    : typeof raw === "object" && raw !== null && "items" in raw && Array.isArray((raw as Record<string, unknown>)["items"])
      ? ((raw as Record<string, unknown>)["items"] as unknown[])
      : null;
  if (Array.isArray(list)) {
    const out: PlanItem[] = [];
    for (let i = 0; i < list.length; i += 1) {
      const entry: unknown = list[i];
      if (typeof entry !== "object" || entry === null) continue;
      const rec = entry as Record<string, unknown>;
      const key = typeof rec["item_key"] === "string" ? rec["item_key"] : `item-${String(i)}`;
      const title = typeof rec["title"] === "string" ? rec["title"] : null;
      const rawState = rec["state"];
      const state: PlanItem["state"] =
        rawState === "pending" || rawState === "in_progress" || rawState === "done" || rawState === "blocked" ? rawState : "pending";
      const ordinal = typeof rec["ordinal"] === "number" ? rec["ordinal"] : i;
      if (title !== null) out.push({ item_key: key, title, state, ordinal });
    }
    return out;
  }
  // Legacy `{ steps, done }` shape tolerated for fixture compatibility.
  if (typeof raw === "object" && raw !== null && "steps" in raw && Array.isArray((raw as Record<string, unknown>)["steps"])) {
    const rec = raw as Record<string, unknown>;
    const done = typeof rec["done"] === "number" ? rec["done"] : 0;
    return (rec["steps"] as unknown[])
      .filter((s): s is string => typeof s === "string")
      .map((title, i): PlanItem => ({
        item_key: `step-${String(i)}`,
        title,
        state: i < done ? "done" : "pending",
        ordinal: i,
      }));
  }
  return [];
}

export function Inspector(props: {
  readonly source: WorkroomSource;
  readonly userId: string;
  readonly tab: string;
  readonly onTab: (tab: string) => void;
  readonly hostHostname?: string | null;
  readonly gddStageSubjectOid?: string | null;
  readonly overviewActiveRuns?: readonly ActiveRunProjection[];
  readonly overviewPendingApprovals?: readonly PendingApprovalProjection[];
  readonly userNames?: UserNameLookup;
}): JSX.Element {
  const view = (): WorkroomSource["view"] => props.source.view;

  // P2-02: Parse ONLY the authoritative daemon-reported `view().diff().patch_preview`,
  // NEVER transcript markdown ```diff fences (so chat cannot spoof the working diff and
  // unrelated timeline entries never reparse diff hunks).
  const authoritativeDiff = createMemo(() => view().diff());
  const diffs = createMemo<readonly DiffFile[]>(() => {
    const patch = authoritativeDiff()?.patch_preview;
    if (typeof patch !== "string" || patch.trim() === "") return [];
    return parseUnifiedDiff(patch).slice(0, 40);
  });

  const gddStage = createMemo(() => view().gddStage());
  const displayOid = createMemo(() => gddStage()?.subject_commit_oid ?? props.gddStageSubjectOid ?? authoritativeDiff()?.head ?? null);

  const planCommand = createMemo(() => view().commands().findLast((c) => c.kind === "update_plan_item"));
  const pendingPlanByKey = createMemo(() => {
    const map = new Map<string, CommandEntry>();
    for (const cmd of view().commands()) {
      if (cmd.kind !== "update_plan_item") continue;
      if (cmd.status !== "pending" && cmd.status !== "unknown") continue;
      const key = cmd.payload["item_key"];
      if (typeof key === "string") map.set(key, cmd);
    }
    return map;
  });
  const planItems = createMemo(() => normalizePlanItems(view().plan()));

  const claimInfo = createMemo(() => {
    const raw = view().worktreeClaim();
    if (typeof raw !== "object" || raw === null) return null;
    const rec = raw as Record<string, unknown>;
    return {
      instanceId: typeof rec["instance_id"] === "string" ? rec["instance_id"] : null,
      worktreeId: typeof rec["worktree_id"] === "string" ? rec["worktree_id"] : null,
      ownerRunId: typeof rec["owner_run_id"] === "string" ? rec["owner_run_id"] : null,
      holderProfile:
        typeof rec["owner_agent_profile"] === "string"
          ? rec["owner_agent_profile"]
          : typeof rec["holder_profile"] === "string"
            ? rec["holder_profile"]
            : null,
      activeSwitchId: typeof rec["active_switch_id"] === "string" ? rec["active_switch_id"] : null,
      branch: authoritativeDiff()?.branch ?? (typeof rec["branch"] === "string" ? rec["branch"] : null),
    };
  });

  // P2-02 & P2-06: Distinguish unloaded (`undefined`) from authoritative empty (`[]`)!
  // Never fall back to one-shot HTTP overview after live channel state is loaded.
  const effectiveActiveRuns = createMemo(() => {
    const live = view().activeRuns();
    return live !== undefined ? live : (props.overviewActiveRuns ?? []);
  });
  const readonlyRuns = createMemo(() => effectiveActiveRuns().filter((r) => r.access_mode === "readonly"));
  const writerRuns = createMemo(() => effectiveActiveRuns().filter((r) => r.access_mode === "writer"));
  const pendingApprovals = createMemo(() => {
    const live = view().pendingApprovals();
    return live !== undefined ? live : (props.overviewPendingApprovals ?? []);
  });

  const participants = createMemo(() => {
    if (props.tab !== "participants") return [] as [string, string][];
    const seen = new Map<string, string>();
    for (const entry of view().entries()) {
      if (entry.type === "event" && entry.event.author_kind !== "system") {
        seen.set(authorLabel(entry.event, props.userNames), entry.event.author_kind);
      }
    }
    return [...seen.entries()].slice(-12);
  });

  const receipts = createMemo(() => {
    if (props.tab !== "memory") return [] as Record<string, unknown>[];
    return view()
      .entries()
      .flatMap((entry) => (entry.type === "event" && entry.event.kind === "switch_receipt" ? [entry.event.payload] : []))
      .slice(-5);
  });

  const citations = createMemo(() => {
    if (props.tab !== "memory") return [];
    return view()
      .entries()
      .flatMap((entry) => {
        if (entry.type !== "event") return [];
        const e = entry.event;
        if (e.archive_session_id == null || e.archive_incarnation_seq == null || e.archive_turn_seq == null) return [];
        return [
          {
            seq: e.seq,
            author: authorLabel(e, props.userNames),
            sessionId: e.archive_session_id,
            incarnation: e.archive_incarnation_seq,
            turnSeq: e.archive_turn_seq,
          },
        ];
      })
      .slice(-10);
  });

  const takeover = createMemo(() => view().commands().findLast((c) => c.kind === "take_driver" || c.kind === "pause_takeover"));
  const approvalCommand = createMemo(() => view().commands().findLast((c) => c.kind === "approve_tool"));
  const approvalByRequestId = createMemo(() => {
    const map = new Map<string, CommandEntry>();
    for (const cmd of view().commands()) {
      if (cmd.kind !== "approve_tool") continue;
      if (cmd.status !== "pending" && cmd.status !== "unknown") continue;
      const id = cmd.payload["approval_request_id"];
      if (typeof id === "string") map.set(id, cmd);
    }
    return map;
  });
  const isDriver = (): boolean => view().driver()?.driver_user_id === props.userId;

  const submitApproval = (approvalId: string, decision: "approved" | "rejected"): void => {
    const existing = approvalByRequestId().get(approvalId);
    if (existing?.status === "pending") return;
    if (existing?.status === "unknown") {
      props.source.send(existing.kind, existing.payload, existing.clientMsgId);
      return;
    }
    props.source.send("approve_tool", {
      approval_request_id: approvalId,
      decision,
    });
  };

  const togglePlanItem = (item: PlanItem): void => {
    const existing = pendingPlanByKey().get(item.item_key);
    if (existing?.status === "pending") return;
    if (existing?.status === "unknown") {
      props.source.send(existing.kind, existing.payload, existing.clientMsgId);
      return;
    }
    const nextState: PlanItem["state"] = item.state === "done" ? "pending" : "done";
    props.source.send("update_plan_item", { item_key: item.item_key, state: nextState });
  };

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
          <TabsPanel value="plan" class="flex flex-col gap-md p-lg">
            <Show when={gddStage()}>
              {(stage) => (
                <div class="flex flex-col gap-xs rounded bg-surface-float p-md font-mono text-mono-xs milled-bevel">
                  <div class="flex items-baseline justify-between gap-sm">
                    <span class="uppercase text-ink-secondary">GDD Stage</span>
                    <span class="text-primary">{stage().stage} · {stage().state}</span>
                  </div>
                  <Show when={stage().subject_commit_oid}>
                    {(oid) => <p class="truncate text-emerald">Frozen subject OID: {oid().slice(0, 16)}</p>}
                  </Show>
                </div>
              )}
            </Show>
            <div class="flex flex-col gap-sm rounded bg-surface-float p-md milled-bevel">
              <div class="flex items-baseline justify-between gap-sm">
                <h2 class="text-label-sm font-semibold text-on-surface">Execution plan</h2>
                <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                  {String(planItems().filter((i) => i.state === "done").length)}/{String(planItems().length)} done
                </span>
              </div>
              <Show when={planItems().length > 0} fallback={<p class="text-body-sm text-ink-secondary">No plan has been published in this workroom.</p>}>
                <ol class="flex flex-col gap-xs text-body-sm text-ink-secondary">
                  <For each={planItems()}>
                    {(item, i) => {
                      const pendingCmd = (): CommandEntry | undefined => pendingPlanByKey().get(item.item_key);
                      const optimisticState = (): PlanItem["state"] => {
                        const cmd = pendingCmd();
                        if (cmd?.status === "pending" && typeof cmd.payload["state"] === "string") {
                          const st = cmd.payload["state"];
                          if (st === "pending" || st === "in_progress" || st === "done" || st === "blocked") return st;
                        }
                        return item.state;
                      };
                      return (
                        <li class="flex items-start gap-sm">
                          <button
                            type="button"
                            disabled={pendingCmd()?.status === "pending"}
                            aria-pressed={optimisticState() === "done" ? "true" : "false"}
                            aria-busy={pendingCmd()?.status === "pending" ? "true" : undefined}
                            aria-label={`Toggle plan item ${String(i() + 1)}: ${item.title}`}
                            class={[
                              "mt-0.5 inline-flex size-5 shrink-0 items-center justify-center rounded-xs border font-mono text-mono-xs disabled:opacity-60",
                              optimisticState() === "done"
                                ? "border-emerald bg-emerald-tint text-emerald"
                                : "border-hairline bg-canvas text-ink-secondary hover:border-primary",
                            ]}
                            onClick={() => togglePlanItem(item)}
                          >
                            <span aria-hidden="true">{pendingCmd()?.status === "pending" ? "…" : optimisticState() === "done" ? "✓" : String(i() + 1)}</span>
                          </button>
                          <div class="min-w-0 flex-1">
                            <span class={optimisticState() === "done" ? "line-through text-ink-secondary" : "text-on-surface"}>{item.title}</span>
                            <span class="ml-xs font-mono text-mono-xs text-ink-secondary">
                              [{optimisticState()}]
                              {pendingCmd()?.status === "pending" ? " · saving…" : pendingCmd()?.status === "unknown" ? " · uncertain (click to retry)" : ""}
                            </span>
                          </div>
                        </li>
                      );
                    }}
                  </For>
                </ol>
              </Show>
              <Show when={planCommand()?.status === "unknown"}>
                <p role="status" class="font-mono text-mono-xs text-amber-ink">
                  Plan toggle delivery uncertain — click the item again to retry safely with the same command ID.
                </p>
              </Show>
              <Show when={planCommand()?.status === "rejected"}>
                <p role="alert" class="font-mono text-mono-xs text-rose">
                  Plan update rejected: {planCommand()?.reason ?? "rejected"}
                </p>
              </Show>
            </div>
          </TabsPanel>

          <TabsPanel value="diff" class="flex flex-col gap-md p-lg">
            <Show
              when={diffs().length > 0}
              fallback={<p class="text-body-sm text-ink-secondary">No authoritative worktree patch reported by the host daemon.</p>}
            >
              <For each={diffs()}>{(file, index) => <DiffCard file={file} oid={displayOid()} defaultOpen={index() === 0} />}</For>
            </Show>
          </TabsPanel>

          <TabsPanel value="participants" class="flex flex-col gap-md p-lg">
            {/* P2-06: Browser native tool approval controls bound to driver permission & turn identity */}
            <Show when={pendingApprovals().length > 0}>
              <div class="flex flex-col gap-xs rounded bg-amber-tint/70 p-md milled-bevel">
                <h2 class="font-mono text-mono-xs uppercase text-amber-ink">Pending Tool Approvals ({String(pendingApprovals().length)})</h2>
                <For each={pendingApprovals()}>
                  {(req) => {
                    // P2-06: Render daemon's real `tool` key as well as `tool_name`, plus `command` and `summary`.
                    const tool =
                      typeof req.payload["tool_name"] === "string" && req.payload["tool_name"] !== ""
                        ? req.payload["tool_name"]
                        : typeof req.payload["tool"] === "string" && req.payload["tool"] !== ""
                          ? req.payload["tool"]
                          : "tool";
                    const cmd = typeof req.payload["command"] === "string" ? req.payload["command"] : "";
                    const summary = typeof req.payload["summary"] === "string" ? req.payload["summary"] : "";
                    const reqCmd = (): CommandEntry | undefined => approvalByRequestId().get(req.approval_id);
                    const unknownDecision = (): string | null => {
                      const entry = reqCmd();
                      if (entry?.status !== "unknown") return null;
                      return typeof entry.payload["decision"] === "string" ? entry.payload["decision"] : null;
                    };
                    return (
                      <div class="flex flex-col gap-xs rounded-sm bg-surface p-sm milled-bevel">
                        <div class="flex items-baseline justify-between gap-sm font-mono text-mono-xs">
                          <span class="font-semibold text-on-surface">{tool}</span>
                          <span class="text-ink-secondary">turn {req.turn_id.slice(0, 16)}</span>
                        </div>
                        <Show when={cmd !== ""}>
                          <code class="truncate rounded-xs bg-code-well px-xs py-0.5 font-mono text-mono-xs text-on-surface">{cmd}</code>
                        </Show>
                        <Show when={summary !== ""}>
                          <p class="text-body-sm text-ink-secondary">{summary}</p>
                        </Show>
                        <div class="flex items-center justify-between gap-xs pt-xs">
                          <span class="text-label-xs text-ink-secondary">
                            {unknownDecision() !== null
                              ? `Previous ${unknownDecision() ?? "decision"} timed out — retry the original command to check its receipt.`
                              : isDriver()
                                ? "Driver decision binds to this run/turn."
                                : "Take Driver to approve or reject."}
                          </span>
                          <div class="flex items-center gap-xs">
                            <Show
                              when={reqCmd()?.status === "unknown"}
                              fallback={
                                <>
                                  <button
                                    type="button"
                                    disabled={!isDriver() || reqCmd()?.status === "pending"}
                                    class="min-h-8 rounded-xs bg-primary px-sm text-label-xs font-semibold text-on-primary disabled:opacity-50"
                                    onClick={() => submitApproval(req.approval_id, "approved")}
                                  >
                                    Approve Tool
                                  </button>
                                  <button
                                    type="button"
                                    disabled={!isDriver() || reqCmd()?.status === "pending"}
                                    class="min-h-8 rounded-xs bg-surface-float px-sm text-label-xs text-rose milled-bevel disabled:opacity-50"
                                    onClick={() => submitApproval(req.approval_id, "rejected")}
                                  >
                                    Reject Tool
                                  </button>
                                </>
                              }
                            >
                              <button
                                type="button"
                                class="min-h-8 rounded-xs bg-primary px-sm text-label-xs font-semibold text-on-primary"
                                onClick={() => submitApproval(req.approval_id, "approved")}
                              >
                                {unknownDecision() === "rejected" ? "Retry Reject Tool" : "Retry Approve Tool"}
                              </button>
                            </Show>
                          </div>
                        </div>
                      </div>
                    );
                  }}
                </For>
                <Show when={approvalCommand()?.status === "rejected"}>
                  <p role="alert" class="font-mono text-mono-xs text-rose">
                    Approval command rejected: {approvalCommand()?.reason ?? "rejected"}
                  </p>
                </Show>
              </div>
            </Show>

            <div class="flex flex-col gap-sm rounded bg-surface-float p-md text-body-sm milled-bevel">
              <div class="flex items-baseline justify-between gap-sm">
                <span class="text-ink-secondary">Host instance</span>
                <span class="font-mono text-mono-xs text-on-surface">{props.hostHostname ?? claimInfo()?.instanceId?.slice(0, 8) ?? "unassigned"}</span>
              </div>
              <div class="flex items-baseline justify-between gap-sm">
                <span class="text-ink-secondary">Writer lock</span>
                <span class="font-mono text-mono-xs tabular-nums text-primary">
                  {claimInfo()?.ownerRunId
                    ? `${profileLabel(claimInfo()?.holderProfile ?? "writer")} · run ${claimInfo()?.ownerRunId?.slice(0, 8) ?? ""}`
                    : "unlocked"}
                  {claimInfo()?.branch ? ` · ${claimInfo()?.branch ?? ""}` : ""}
                </span>
              </div>
              <div class="flex items-baseline justify-between gap-sm">
                <span class="text-ink-secondary">Concurrent runs</span>
                <span class="font-mono text-mono-xs tabular-nums text-on-surface">
                  {String(writerRuns().length)} writer · {String(readonlyRuns().length)} readonly
                </span>
              </div>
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
                  {view().driver()?.driver_user_id ? resolveUserName(view().driver()?.driver_user_id, null, props.userNames) : "none"} · rev{" "}
                  {String(view().driver()?.driver_revision ?? 0)}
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
            <div class="flex flex-col gap-md">
              <div class="flex flex-col gap-sm rounded bg-surface-float p-md text-body-sm text-ink-secondary milled-bevel">
                <h2 class="text-label-sm font-semibold text-on-surface">Fidelity receipts</h2>
                <For each={receipts()} fallback={<p>No fidelity receipts in the loaded part of the timeline.</p>}>
                  {(payload) => {
                    const r = extractFidelityReceipt(payload);
                    return (
                      <div class="flex flex-col gap-xs border-t border-hairline pt-xs first:border-0 first:pt-0">
                        <p class="font-mono text-mono-xs tabular-nums text-on-surface">
                          {r.fromProfile ? `${profileLabel(r.fromProfile)} → ` : ""}
                          {r.toProfile ? profileLabel(r.toProfile) : "target"}
                        </p>
                        <p class="font-mono text-mono-xs text-ink-secondary">
                          converted:{r.converted} · installed:{r.installed} · loaded:{r.loaded} · resumed:{r.resumed}
                        </p>
                        <Show when={r.losses.length > 0}>
                          <p class="font-mono text-mono-xs text-amber-ink">losses: {r.losses.join(", ")}</p>
                        </Show>
                      </div>
                    );
                  }}
                </For>
              </div>
              <div class="flex flex-col gap-sm rounded bg-surface-float p-md text-body-sm text-ink-secondary milled-bevel">
                <div class="flex items-baseline justify-between gap-sm">
                  <h2 class="text-label-sm font-semibold text-on-surface">Linked archive citations</h2>
                  <a href="/portal/sessions?view=memory" class="font-mono text-mono-xs text-primary hover:underline">
                    Team Memory →
                  </a>
                </div>
                <For each={citations()} fallback={<p>No linked archive turns in the loaded window.</p>}>
                  {(cite) => (
                    <a
                      href={`/portal/archive/${encodeURIComponent(cite.sessionId)}?incarnation=${String(cite.incarnation)}#turn-${String(cite.turnSeq)}`}
                      class="flex items-baseline justify-between gap-sm font-mono text-mono-xs tabular-nums text-primary hover:underline"
                    >
                      <span class="truncate">#{String(cite.seq)} · {cite.author}</span>
                      <span class="shrink-0">turn #{String(cite.turnSeq)} →</span>
                    </a>
                  )}
                </For>
              </div>
            </div>
          </TabsPanel>
        </div>
      </Tabs>
      <div class="frosted-md flex items-center justify-between gap-md border-t border-hairline bg-surface/80 px-lg py-md">
        <span class="truncate font-mono text-mono-xs tabular-nums text-ink-secondary">
          <Show
            when={authoritativeDiff()}
            fallback={
              <>
                {String(diffs().length)} {diffs().length === 1 ? "file" : "files"} changed
              </>
            }
          >
            {(d) => (
              <>
                {d().branch || "detached"}
                {d().head ? `@${d().head?.slice(0, 7) ?? ""}` : ""} ·{" "}
                {d().dirty ? (
                  <span class="text-amber-ink">{String(d().changed_paths ?? diffs().length)} dirty paths</span>
                ) : (
                  <span class="text-emerald">clean</span>
                )}
              </>
            )}
          </Show>
        </span>
        <button
          type="button"
          class="inline-flex h-7 shrink-0 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary"
          onClick={() => props.onTab(props.tab === "plan" ? "diff" : "plan")}
        >
          {props.tab === "plan" ? "Inspect Diff" : "View Plan"}
        </button>
      </div>
    </aside>
  );
}
