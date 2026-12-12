import type { JSX } from "@solidjs/web";
import { createEffect, createMemo, createSignal, For, onSettled, Show, useContext } from "solid-js";
import { connectFleetPresence, type FleetPresenceHandle, type FleetPresenceStatus } from "../lib/fleet-presence.ts";
import { readPreference, writePreference } from "../lib/persist.ts";
import { approveHarnessArtifact, consentMergeProposal, fetchFleet, formatApiError } from "../lib/portal-api.ts";
import type { BundleArtifact, CliCapability, FleetInstance, FleetResponse, MergeProposal } from "../lib/portal-schemas.ts";
import { Dialog, DialogClose, DialogSurface, createDialogController } from "../primitives/dialog.tsx";
import { Icon } from "../shell/icons.tsx";
import { SessionContext } from "../shell/session.tsx";
import { parseUnifiedDiff } from "../workroom/diff.ts";
import { DiffLines } from "../workroom/inspector.tsx";
import { profileLabel } from "../workroom/rows.tsx";

function isPositiveCapability(val: string | boolean | null | undefined): boolean {
  return val === true || (typeof val === "string" && val !== "" && val !== "none" && val !== "unsupported" && val !== "unknown");
}

function isNegativeCapability(val: string | boolean | null | undefined): boolean {
  return val === false || val === "none" || val === "unsupported";
}

/**
 * Formats an honest capability cell distinguishing verified/effective values,
 * declared-only values, negative (`false` / `none` / `unsupported`), and missing (`—`).
 */
function formatCapabilityCell(
  effective: string | boolean | null | undefined,
  declared: string | boolean | null | undefined,
): { readonly label: string; readonly tone: "positive" | "negative" | "declared" | "unknown" } {
  if (effective !== undefined && effective !== null) {
    if (isPositiveCapability(effective)) return { label: typeof effective === "boolean" ? "yes" : effective, tone: "positive" };
    if (declared !== undefined && declared !== null && isPositiveCapability(declared)) {
      return { label: `declared: ${typeof declared === "boolean" ? "yes" : declared}`, tone: "declared" };
    }
    if (isNegativeCapability(effective)) return { label: typeof effective === "boolean" ? "no" : effective, tone: "negative" };
  }
  if (declared !== undefined && declared !== null) {
    if (isPositiveCapability(declared)) return { label: `declared: ${typeof declared === "boolean" ? "yes" : declared}`, tone: "declared" };
    if (isNegativeCapability(declared)) return { label: typeof declared === "boolean" ? "no" : declared, tone: "negative" };
  }
  return { label: "—", tone: "unknown" };
}

function summarizeCliReport(cli: CliCapability) {
  const eff = cli.capabilities;
  const decl = cli.declared_capabilities;
  return {
    installed: cli.installed === true ? "installed" : cli.installed === false ? "not installed" : "unknown",
    steer: formatCapabilityCell(eff?.steer_mode ?? cli.steer_mode, decl?.steer_mode),
    readonly: formatCapabilityCell(eff?.readonly_enforcement ?? cli.readonly_mode, decl?.readonly_enforcement),
    approve: formatCapabilityCell(eff?.approval_bridge ?? cli.approval_bridge, decl?.approval_bridge),
    ccc: formatCapabilityCell(cli.verified?.local_ccc_resolved ?? eff?.local_ccc_target ?? cli.ccc_switch, decl?.local_ccc_target),
  };
}

function toneClass(tone: "positive" | "negative" | "declared" | "unknown"): string {
  if (tone === "positive") return "text-emerald";
  if (tone === "declared") return "text-amber-ink";
  return "text-ink-secondary";
}

function MergeProposalDiff(props: { readonly proposal: MergeProposal; readonly canConsent: boolean; readonly onConsent: (proposal: MergeProposal) => void }): JSX.Element {
  const files = createMemo(() => parseUnifiedDiff(props.proposal.unified_diff));
  return (
    <div class="flex flex-col gap-md">
      <div class="flex flex-wrap items-baseline justify-between gap-sm font-mono text-mono-xs tabular-nums text-ink-secondary">
        <span>Target: {props.proposal.target_path}</span>
        <span>preview sha256: {props.proposal.preview_sha256.slice(0, 16)}…</span>
      </div>
      <div class="max-h-80 overflow-auto rounded bg-code-well font-mono text-mono-xs leading-5 tabular-nums milled-bevel">
        <Show
          when={files().length > 0}
          fallback={<pre class="p-md whitespace-pre-wrap text-on-surface">{props.proposal.unified_diff}</pre>}
        >
          <For each={files()}>{(file) => <DiffLines lines={file.lines} />}</For>
        </Show>
      </div>
      <div class="flex items-center justify-between gap-sm">
        <span class="text-label-xs text-ink-secondary">
          {props.canConsent
            ? "Consent binds to this exact reviewed preview hash."
            : "Only the owning instance member can consent to personal mixed-config merges."}
        </span>
        <Show when={props.proposal.state === "pending"}>
          <button
            type="button"
            disabled={!props.canConsent}
            class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-50"
            onClick={() => props.onConsent(props.proposal)}
          >
            Consent &amp; Apply
          </button>
        </Show>
      </div>
    </div>
  );
}

export interface InstancesFleetViewProps {
  readonly data: FleetResponse | null;
  readonly loading: boolean;
  readonly error: string | null;
  readonly statusMessage: string | null;
  readonly mutationError?: string | null;
  readonly presenceStatus?: FleetPresenceStatus;
  readonly liveOnlineIds?: ReadonlySet<string> | null;
  readonly currentUserId: string;
  readonly onRefresh?: () => void;
  readonly onApproveArtifact: (instanceId: string, artifact: BundleArtifact) => void;
  readonly onConsentProposal: (proposal: MergeProposal) => void;
}

export function InstancesFleetView(props: InstancesFleetViewProps): JSX.Element {
  const [selectedInstanceId, setSelectedInstanceId] = createSignal<string | null>(null);
  const [expandedInstanceId, setExpandedInstanceId] = createSignal<string | null>(null);
  const [inspectProposal, setInspectProposal] = createSignal<MergeProposal | null>(null);
  const [inspectArtifact, setInspectArtifact] = createSignal<BundleArtifact | null>(null);
  const diffDialog = createDialogController();
  const artifactDialog = createDialogController();
  let returnFocusEl: HTMLElement | null = null;
  let scrollEl: HTMLDivElement | undefined;

  // P2-09: Defer scroll restoration until async fleet data has loaded & mounted its scroll range.
  // Never overwrite saved scrollTop with clamped `0` during subsequent refreshes.
  const fleetScrollKey = "scroll:route:instances";
  const readSavedFleetScroll = (): number => {
    const raw = Number(readPreference(fleetScrollKey));
    return Number.isFinite(raw) && raw > 0 ? raw : 0;
  };
  let pendingScrollRestore: number | null = readSavedFleetScroll() || null;
  let userScrolled = false;
  let restoringNow = false;

  createEffect(
    () => [props.loading, props.data !== null] as const,
    ([loading, loaded]) => {
      const target = scrollEl;
      if (loading) {
        const saved = readSavedFleetScroll();
        if (saved > 0) pendingScrollRestore = saved;
        return;
      }
      if (!loaded || pendingScrollRestore === null || target === undefined) return;
      const desired = pendingScrollRestore;
      queueMicrotask(() => {
        if (props.loading || target !== scrollEl) return;
        restoringNow = true;
        target.scrollTop = desired;
        pendingScrollRestore = null;
        queueMicrotask(() => {
          restoringNow = false;
        });
      });
    },
  );
  onSettled(() => {
    return () => {
      if (!props.loading && scrollEl !== undefined && pendingScrollRestore === null && (userScrolled || scrollEl.scrollTop > 0)) {
        writePreference(fleetScrollKey, scrollEl.scrollTop > 0 ? String(Math.round(scrollEl.scrollTop)) : null);
      }
    };
  });

  // P2-05: When the browser Fleet Presence channel is disconnected, treat last live online IDs as stale!
  const isInstanceOnline = (inst: FleetInstance): boolean => {
    if (props.presenceStatus === "disconnected") return false;
    const live = props.liveOnlineIds;
    if (live !== undefined && live !== null) return live.has(inst.instance_id);
    return inst.online;
  };

  const presenceLabel = (inst: FleetInstance): string => {
    if (isInstanceOnline(inst)) return "online";
    if (props.presenceStatus === "disconnected") return "presence offline";
    // A live Fleet Presence snapshot is authoritative: the enveloping fleet response may still
    // describe the instance as online until the next explicit refresh.
    if (props.liveOnlineIds !== undefined && props.liveOnlineIds !== null) return "disconnected";
    return inst.presence_state ?? "disconnected";
  };

  const onlineCount = createMemo(() => (props.data?.instances ?? []).filter((i) => isInstanceOnline(i)).length);
  const offlineCount = createMemo(() => (props.data?.instances ?? []).length - onlineCount());
  const selectedInstance = createMemo<FleetInstance | null>(() => {
    const instances = props.data?.instances ?? [];
    const expandedId = expandedInstanceId();
    if (expandedId !== null) {
      const found = instances.find((i) => i.instance_id === expandedId);
      if (found !== undefined) return found;
    }
    return instances.find((i) => i.instance_id === selectedInstanceId()) ?? instances[0] ?? null;
  });
  const currentRevision = (): number | null => props.data?.current_bundle?.revision ?? null;

  const openMergeDialog = (proposal: MergeProposal, trigger: HTMLElement): void => {
    returnFocusEl = trigger;
    setInspectProposal(proposal);
  };

  return (
    <main class="flex min-w-0 flex-1 flex-col bg-transparent" data-presence-status={props.presenceStatus ?? "unknown"}>
      <header class="frosted-md flex min-h-[52px] items-center justify-between gap-lg border-b border-hairline bg-surface/80 px-xl">
        <div class="flex items-center gap-sm">
          <span class="font-mono text-mono-sm text-ink-secondary">symmetry</span>
          <span class="text-ink-muted" aria-hidden="true">/</span>
          <h1 class="text-title-md text-on-surface">Instances &amp; Harness</h1>
        </div>
        <div class="flex items-center gap-md">
          <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
            {String((props.data?.instances ?? []).length)} machines
            {currentRevision() === null ? "" : ` · bundle v${String(currentRevision())}`}
          </span>
          <Show when={props.onRefresh}>
            {(refresh) => (
              <button
                type="button"
                class="inline-flex h-7 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary"
                onClick={() => refresh()()}
              >
                Refresh Fleet
              </button>
            )}
          </Show>
        </div>
      </header>

      <div
        ref={scrollEl}
        class="min-h-0 flex-1 overflow-y-auto px-xl py-xl"
        onScroll={(e) => {
          if (props.loading || restoringNow) return;
          const top = Math.round(e.currentTarget.scrollTop);
          if (pendingScrollRestore !== null && top < pendingScrollRestore) return;
          pendingScrollRestore = null;
          userScrolled = true;
          writePreference(fleetScrollKey, top > 0 ? String(top) : null);
        }}
      >
        <div class="mx-auto flex w-full max-w-[1000px] flex-col gap-2xl">
          <Show when={props.error}>
            {(msg) => <p role="alert" class="rounded bg-rose-tint p-md text-body-sm text-rose milled-bevel">{msg()}</p>}
          </Show>
          <Show when={props.mutationError}>
            {(msg) => <p role="alert" class="rounded bg-rose-tint p-md text-body-sm text-rose milled-bevel">{msg()}</p>}
          </Show>
          <Show when={props.statusMessage}>
            {(msg) => <p role="status" class="rounded bg-surface-float px-md py-sm text-label-sm text-on-surface milled-bevel">{msg()}</p>}
          </Show>

          <Show when={!props.loading} fallback={<p role="status" class="text-body-sm text-ink-secondary">Loading connected fleet…</p>}>
            {/* SECTION 1: CONNECTED TEAM & AUTOMATION INSTANCES */}
            <section aria-labelledby="instances-heading" class="flex flex-col gap-md">
              <div class="flex items-baseline justify-between gap-md">
                <div>
                  <h2 id="instances-heading" class="text-title-md text-on-surface">Connected Team Instances</h2>
                  <p class="mt-xs text-body-sm text-ink-secondary">
                    Active developer workstations running the Symmetry daemon and local agent harnesses.
                  </p>
                </div>
                <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                  {String(onlineCount())} online · {String(offlineCount())} disconnected
                </span>
              </div>

              <div class="overflow-hidden rounded bg-surface milled-bevel dual-shadow">
                <Show
                  when={(props.data?.instances ?? []).length > 0}
                  fallback={<p class="p-xl text-center text-body-sm text-ink-secondary">No enrolled instances yet.</p>}
                >
                  <table class="w-full border-collapse text-left">
                    <thead>
                      <tr class="border-b border-hairline bg-code-well text-label-xs uppercase text-ink-secondary">
                        <th class="px-lg py-sm font-medium">Member</th>
                        <th class="px-lg py-sm font-medium">Machine</th>
                        <th class="px-lg py-sm font-medium">OS</th>
                        <th class="px-lg py-sm font-medium">Installed CLIs</th>
                        <th class="px-lg py-sm text-right font-medium">Harness Sync</th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-hairline text-body-sm">
                      <For each={props.data?.instances ?? []}>
                        {(inst) => {
                          const expanded = (): boolean => expandedInstanceId() === inst.instance_id;
                          const online = (): boolean => isInstanceOnline(inst);
                          // P2-05: Only list CLIs where `installed !== false` as installed!
                          const installedClis = (): CliCapability[] => inst.harnesses.filter((cli) => cli.installed !== false);
                          return (
                            <>
                              <tr
                                class={[
                                  "spring-row hover:bg-code-well",
                                  { "bg-surface-float/60": expanded() },
                                ]}
                              >
                                <td class="px-lg py-md">
                                  {/* P3-19: Keyboard-selectable named row button for expandable diagnostics disclosure */}
                                  <button
                                    type="button"
                                    aria-expanded={expanded() ? "true" : "false"}
                                    title={`Inspect diagnostics for ${inst.member_name} on ${inst.hostname}`}
                                    class="flex items-center gap-sm text-left focus:outline-none focus:underline"
                                    onClick={() => {
                                      setSelectedInstanceId(inst.instance_id);
                                      setExpandedInstanceId((cur) => (cur === inst.instance_id ? null : inst.instance_id));
                                    }}
                                  >
                                    <span
                                      class={[
                                        "size-1.5 shrink-0 rounded-full",
                                        online() ? "bg-emerald jewel-emerald breathe-pulse" : "bg-ink-muted",
                                      ]}
                                      aria-hidden="true"
                                    />
                                    <span class="font-medium text-on-surface">{inst.member_name}</span>
                                    <Show when={inst.instance_kind !== "member"}>
                                      <span class="font-mono text-mono-xs text-ink-secondary" aria-hidden="true">· {inst.instance_kind}</span>
                                    </Show>
                                    <span class="sr-only"> — Inspect diagnostics on {inst.hostname} ({presenceLabel(inst)})</span>
                                  </button>
                                </td>
                                <td class="px-lg py-md font-mono text-mono-xs text-on-surface">{inst.hostname}</td>
                                <td class="px-lg py-md font-mono text-mono-xs text-ink-secondary">{inst.os}</td>
                                <td class="px-lg py-md">
                                  <div class="flex flex-wrap items-center gap-sm font-mono text-mono-xs text-ink-secondary">
                                    <For
                                      each={installedClis()}
                                      fallback={<span class="text-ink-secondary">No installed CLIs reported</span>}
                                    >
                                      {(cli, index) => (
                                        <>
                                          <Show when={index() > 0}>
                                            <span class="text-hairline" aria-hidden="true">·</span>
                                          </Show>
                                          <span class="text-on-surface">
                                            {profileLabel(cli.kind)}
                                            <Show when={cli.version}>
                                              {(ver) => <span class="text-ink-secondary"> ({ver()})</span>}
                                            </Show>
                                          </span>
                                        </>
                                      )}
                                    </For>
                                  </div>
                                </td>
                                <td class="px-lg py-md text-right font-mono text-mono-xs tabular-nums">
                                  <Show
                                    when={inst.drift_count === 0}
                                    fallback={
                                      <span class="inline-flex items-center gap-xs text-on-surface">
                                        <span class="size-1.5 rounded-full bg-amber jewel-amber" aria-hidden="true" />
                                        bundle {inst.bundle_revision === null ? "?" : `v${String(inst.bundle_revision)}`} · {String(inst.drift_count)} drift
                                      </span>
                                    }
                                  >
                                    <span class="text-emerald">
                                      bundle {inst.bundle_revision === null ? "pending" : `v${String(inst.bundle_revision)} · synced`}
                                    </span>
                                  </Show>
                                </td>
                              </tr>
                              <Show when={expanded()}>
                                <tr class="bg-code-well/50">
                                  <td colspan="5" class="p-lg">
                                    <div aria-label="Selected instance diagnostics" class="grid grid-cols-1 gap-md lg:grid-cols-2">
                                      <div class="flex flex-col gap-sm rounded bg-surface p-md milled-bevel">
                                        <div class="flex items-baseline justify-between gap-sm">
                                          <h3 class="text-title-sm text-on-surface">CLI Capability Matrix · {inst.hostname}</h3>
                                          <span class="font-mono text-mono-xs text-ink-secondary">
                                            {inst.os} / {inst.arch} · {presenceLabel(inst)}
                                          </span>
                                        </div>
                                        <Show
                                          when={inst.harnesses.length > 0}
                                          fallback={<p class="text-body-sm text-ink-secondary">No capability matrix reported by this instance yet.</p>}
                                        >
                                          <table class="w-full border-collapse text-left font-mono text-mono-xs tabular-nums">
                                            <thead>
                                              <tr class="border-b border-hairline text-ink-secondary">
                                                <th class="py-xs pr-sm font-medium">CLI</th>
                                                <th class="py-xs pr-sm font-medium">Status</th>
                                                <th class="py-xs pr-sm font-medium">Steer</th>
                                                <th class="py-xs pr-sm font-medium">Readonly</th>
                                                <th class="py-xs pr-sm font-medium">Approve</th>
                                                <th class="py-xs font-medium">ccc</th>
                                              </tr>
                                            </thead>
                                            <tbody class="divide-y divide-hairline">
                                              <For each={inst.harnesses}>
                                                {(cli) => {
                                                  const summary = summarizeCliReport(cli);
                                                  return (
                                                    <tr>
                                                      <td class="py-xs pr-sm text-on-surface">{profileLabel(cli.kind)}</td>
                                                      <td class={["py-xs pr-sm", cli.installed === false ? "text-rose" : "text-ink-secondary"]}>
                                                        {summary.installed}
                                                      </td>
                                                      <td class={["py-xs pr-sm", toneClass(summary.steer.tone)]}>{summary.steer.label}</td>
                                                      <td class={["py-xs pr-sm", toneClass(summary.readonly.tone)]}>{summary.readonly.label}</td>
                                                      <td class={["py-xs pr-sm", toneClass(summary.approve.tone)]}>{summary.approve.label}</td>
                                                      <td class={["py-xs", toneClass(summary.ccc.tone)]}>{summary.ccc.label}</td>
                                                    </tr>
                                                  );
                                                }}
                                              </For>
                                            </tbody>
                                          </table>
                                        </Show>
                                      </div>

                                      <div class="flex flex-col gap-sm rounded bg-surface p-md milled-bevel">
                                        <div class="flex items-baseline justify-between gap-sm">
                                          <h3 class="text-title-sm text-on-surface">Sync &amp; Drift Provenance</h3>
                                          <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                                            {inst.manifest_sha256 ? `SHA ${inst.manifest_sha256.slice(0, 8)}` : "unreported"}
                                          </span>
                                        </div>
                                        <Show
                                          when={inst.provenance.length > 0}
                                          fallback={<p class="text-body-sm text-ink-secondary">No provenance entries recorded for this instance.</p>}
                                        >
                                          <ul class="flex flex-col gap-xs font-mono text-mono-xs text-ink-secondary">
                                            <For each={inst.provenance}>
                                              {(entry) => (
                                                <li class="flex items-baseline justify-between gap-sm rounded-xs bg-code-well px-sm py-xs">
                                                  <span class="truncate text-on-surface">{entry.target_path ?? entry.artifact_id ?? "artifact"}</span>
                                                  <span class={["shrink-0", entry.status ? "text-amber-ink" : "text-ink-secondary"]}>
                                                    {entry.status ?? entry.summary ?? (entry.content_sha256 ? `applied · ${entry.content_sha256.slice(0, 8)}` : "recorded")}
                                                  </span>
                                                </li>
                                              )}
                                            </For>
                                          </ul>
                                        </Show>
                                      </div>
                                    </div>
                                  </td>
                                </tr>
                              </Show>
                            </>
                          );
                        }}
                      </For>
                    </tbody>
                  </table>
                </Show>
              </div>
            </section>

            {/* SECTION 2: TEAM HARNESS BUNDLE, EXECUTABLE APPROVALS & MERGE PROPOSALS */}
            <section aria-labelledby="bundle-heading" class="flex flex-col gap-md">
              <div class="flex items-baseline justify-between gap-md">
                <div>
                  <h2 id="bundle-heading" class="text-title-md text-on-surface">Team Harness Bundle (Skills, Rules &amp; MCP)</h2>
                  <p class="mt-xs text-body-sm text-ink-secondary">
                    Content-addressed team skills, standing rules, and executable MCP approvals.
                  </p>
                </div>
                <Show when={props.data?.current_bundle}>
                  {(bundle) => (
                    <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                      v{String(bundle().revision)} · SHA {bundle().manifest_sha256.slice(0, 8)}
                    </span>
                  )}
                </Show>
              </div>

              {/* Compact Pending Confirmation Row (Stitch amber banner) */}
              <Show when={(props.data?.pending_approvals ?? []).length > 0}>
                <div class="flex flex-col gap-xs">
                  <For each={props.data?.pending_approvals ?? []}>
                    {(artifact) => (
                      <div class="flex flex-wrap items-center justify-between gap-lg rounded bg-amber-tint px-lg py-md milled-bevel">
                        <div class="flex min-w-0 items-center gap-sm">
                          <span class="size-1.5 shrink-0 rounded-full bg-amber jewel-amber" aria-hidden="true" />
                          <span class="truncate text-body-sm text-on-surface">
                            Pending confirmation:{" "}
                            <code class="rounded-xs border border-hairline bg-surface px-xs font-mono text-mono-xs">{artifact.id}</code>{" "}
                            <span class="text-ink-secondary">({artifact.kind} · {artifact.target_path})</span>
                          </span>
                        </div>
                        <div class="flex shrink-0 items-center gap-sm">
                          <button
                            type="button"
                            class="inline-flex h-7 items-center rounded-sm border border-hairline bg-surface px-sm py-xs text-label-sm text-ink-secondary transition-colors duration-spring ease-spring hover:text-on-surface"
                            onClick={() => setInspectArtifact(artifact)}
                          >
                            Inspect
                          </button>
                          <button
                            type="button"
                            disabled={selectedInstance() === null}
                            class="inline-flex h-7 items-center rounded-sm border border-hairline bg-surface px-sm py-xs text-label-sm text-on-surface transition-colors duration-spring ease-spring hover:text-primary disabled:opacity-50"
                            onClick={() => {
                              const inst = selectedInstance();
                              if (inst !== null) props.onApproveArtifact(inst.instance_id, artifact);
                            }}
                          >
                            Confirm &amp; Sync
                          </button>
                        </div>
                      </div>
                    )}
                  </For>
                </div>
              </Show>

              {/* Bundle Artifacts Table */}
              <div class="overflow-hidden rounded bg-surface milled-bevel dual-shadow">
                <Show
                  when={(props.data?.current_bundle?.artifacts ?? []).length > 0}
                  fallback={<p class="p-lg text-body-sm text-ink-secondary">No harness bundle artifacts published yet.</p>}
                >
                  <table class="w-full border-collapse text-left">
                    <thead>
                      <tr class="border-b border-hairline bg-code-well text-label-xs uppercase text-ink-secondary">
                        <th class="px-lg py-sm font-medium">Artifact</th>
                        <th class="px-lg py-sm font-medium">Kind</th>
                        <th class="px-lg py-sm font-medium">Scope</th>
                        <th class="px-lg py-sm font-medium">Target</th>
                        <th class="px-lg py-sm text-right font-medium">Approval</th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-hairline text-body-sm">
                      <For each={props.data?.current_bundle?.artifacts ?? []}>
                        {(art) => {
                          const state = art.approval_state ?? (!art.executable ? "not_required" : art.approved ? "approved" : "pending");
                          return (
                            <tr class="spring-row hover:bg-code-well">
                              <td class="px-lg py-md font-mono text-mono-xs font-medium text-on-surface">{art.id}</td>
                              <td class="px-lg py-md text-label-sm text-ink-secondary">{art.kind}</td>
                              <td class="px-lg py-md font-mono text-mono-xs text-ink-secondary">{art.scope}</td>
                              <td class="px-lg py-md font-mono text-mono-xs text-ink-secondary">{art.target_path}</td>
                              <td class="px-lg py-md text-right font-mono text-mono-xs">
                                <span
                                  class={
                                    state === "approved"
                                      ? "text-emerald"
                                      : state === "pending"
                                        ? "text-amber-ink"
                                        : "text-ink-secondary"
                                  }
                                >
                                  {state === "approved" ? "approved" : state === "pending" ? "pending approval" : "not required"}
                                </span>
                              </td>
                            </tr>
                          );
                        }}
                      </For>
                    </tbody>
                  </table>
                </Show>
              </div>

              {/* Mixed-Config Merge Proposals (subtle disclosure) */}
              <Show when={(props.data?.merge_proposals ?? []).length > 0}>
                <details class="group rounded bg-surface/80 milled-bevel">
                  <summary class="flex cursor-pointer list-none items-center justify-between gap-sm px-lg py-md text-label-sm font-medium text-on-surface hover:bg-code-well/60">
                    <span class="flex items-center gap-sm">
                      <Icon name="chevron" size={14} class="text-ink-secondary transition-transform duration-spring ease-spring group-open:rotate-180" />
                      <span>Mixed-Config Merge Proposals</span>
                    </span>
                    <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                      {String((props.data?.merge_proposals ?? []).length)}
                    </span>
                  </summary>
                  <ul class="divide-y divide-hairline border-t border-hairline px-lg">
                    <For each={props.data?.merge_proposals ?? []}>
                      {(proposal) => (
                        <li class="flex flex-wrap items-center justify-between gap-sm py-sm">
                          <div class="min-w-0 font-mono text-mono-xs">
                            <span class="text-on-surface">{proposal.artifact_id}</span>
                            <span class="text-ink-secondary"> · {proposal.hostname} · {proposal.target_path}</span>
                          </div>
                          <div class="flex items-center gap-sm">
                            <span class={["font-mono text-mono-xs", proposal.state === "pending" ? "text-amber-ink" : "text-emerald"]}>
                              {proposal.state}
                            </span>
                            <button
                              type="button"
                              aria-haspopup="dialog"
                              class="inline-flex h-7 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary"
                              onClick={(e) => openMergeDialog(proposal, e.currentTarget)}
                            >
                              Inspect Diff
                            </button>
                          </div>
                        </li>
                      )}
                    </For>
                  </ul>
                </details>
              </Show>

              {/* Bundle Revision History (subtle disclosure) */}
              <Show when={(props.data?.revisions ?? []).length > 0}>
                <details class="group rounded bg-surface/80 milled-bevel">
                  <summary class="flex cursor-pointer list-none items-center justify-between gap-sm px-lg py-md text-label-sm font-medium text-on-surface hover:bg-code-well/60">
                    <span class="flex items-center gap-sm">
                      <Icon name="chevron" size={14} class="text-ink-secondary transition-transform duration-spring ease-spring group-open:rotate-180" />
                      <span>Bundle Revision History</span>
                    </span>
                    <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                      {String((props.data?.revisions ?? []).length)}
                    </span>
                  </summary>
                  <ul class="divide-y divide-hairline border-t border-hairline px-lg font-mono text-mono-xs tabular-nums">
                    <For each={props.data?.revisions ?? []}>
                      {(rev) => (
                        <li class="flex items-baseline justify-between gap-sm py-xs text-ink-secondary">
                          <span class="text-on-surface">
                            v{String(rev.revision)} · {rev.manifest_sha256.slice(0, 10)} · {rev.origin}
                            {rev.note ? ` · ${rev.note}` : ""}
                          </span>
                          <span>{rev.inserted_at?.slice(0, 10) ?? ""}</span>
                        </li>
                      )}
                    </For>
                  </ul>
                </details>
              </Show>
            </section>
          </Show>
        </div>
      </div>

      {/* Mixed-Config Merge Diff Modal with deterministic focus return (P3-19) */}
      <Dialog
        controller={diffDialog}
        open={inspectProposal() !== null}
        onOpenChange={(open: boolean) => {
          if (!open) setInspectProposal(null);
        }}
        onOpenChangeComplete={(open: boolean) => {
          if (!open) {
            const target = returnFocusEl;
            returnFocusEl = null;
            if (target?.isConnected === true) target.focus();
          }
        }}
      >
        <DialogSurface title="Mixed-config merge diff" description="Review the exact managed-key diff before consenting.">
          <Show when={inspectProposal()}>
            {(proposal) => (
              <div class="flex flex-col gap-md">
                <MergeProposalDiff
                  proposal={proposal()}
                  canConsent={proposal().owner_user_id === props.currentUserId}
                  onConsent={(p) => {
                    props.onConsentProposal(p);
                    setInspectProposal(null);
                  }}
                />
                <div class="flex justify-end">
                  <DialogClose class="inline-flex min-h-9 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel">
                    Close
                  </DialogClose>
                </div>
              </div>
            )}
          </Show>
        </DialogSurface>
      </Dialog>
      {/* Pending Artifact Inspection Modal */}
      <Dialog
        controller={artifactDialog}
        open={inspectArtifact() !== null}
        onOpenChange={(open: boolean) => {
          if (!open) setInspectArtifact(null);
        }}
      >
        <DialogSurface title="Inspect pending bundle artifact" description="Verify artifact metadata and target path before approving execution.">
          <Show when={inspectArtifact()}>
            {(artifact) => (
              <div class="flex flex-col gap-md font-mono text-mono-xs">
                <div class="flex flex-col gap-xs rounded bg-code-well p-md milled-bevel">
                  <div class="flex justify-between gap-sm">
                    <span class="text-ink-secondary">Artifact</span>
                    <span class="text-on-surface">{artifact().id}</span>
                  </div>
                  <div class="flex justify-between gap-sm">
                    <span class="text-ink-secondary">Kind / Scope</span>
                    <span class="text-on-surface">{artifact().kind} · {artifact().scope}</span>
                  </div>
                  <div class="flex justify-between gap-sm">
                    <span class="text-ink-secondary">Target path</span>
                    <span class="truncate text-on-surface">{artifact().target_path}</span>
                  </div>
                  <div class="flex justify-between gap-sm">
                    <span class="text-ink-secondary">Content SHA-256</span>
                    <span class="text-on-surface">{artifact().content_sha256.slice(0, 16)}</span>
                  </div>
                </div>
                <div class="flex justify-end gap-sm">
                  <DialogClose class="inline-flex h-7 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel">
                    Close
                  </DialogClose>
                  <button
                    type="button"
                    disabled={selectedInstance() === null}
                    class="inline-flex h-7 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-50"
                    onClick={() => {
                      const inst = selectedInstance();
                      if (inst !== null) {
                        props.onApproveArtifact(inst.instance_id, artifact());
                        setInspectArtifact(null);
                      }
                    }}
                  >
                    Confirm &amp; Sync
                  </button>
                </div>
              </div>
            )}
          </Show>
        </DialogSurface>
      </Dialog>
    </main>
  );
}

export default function InstancesPage(): JSX.Element {
  const user = useContext(SessionContext);
  const [data, setData] = createSignal<FleetResponse | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const [statusMessage, setStatusMessage] = createSignal<string | null>(null);
  const [mutationError, setMutationError] = createSignal<string | null>(null);
  const [presenceStatus, setPresenceStatus] = createSignal<FleetPresenceStatus>("connecting");
  const [liveOnlineIds, setLiveOnlineIds] = createSignal<ReadonlySet<string> | null>(null);

  const load = (signal?: AbortSignal): void => {
    setLoading(true);
    setError(null);
    void fetchFleet(signal).then((res) => {
      if (signal?.aborted) return;
      setLoading(false);
      if (res.ok) setData(res.data);
      else setError(formatApiError(res.error, "Failed to load fleet"));
    });
  };

  onSettled(() => {
    const controller = new AbortController();
    load(controller.signal);
    return () => controller.abort();
  });

  // P2-05: Join scoped Phoenix Presence channel `fleet:<team_id>` once team_id is loaded.
  createEffect(
    () => data()?.team_id,
    (teamId) => {
      if (typeof teamId !== "string" || teamId === "") return;
      const handle: FleetPresenceHandle = connectFleetPresence(teamId, {
        onOnlineIds: (ids) => setLiveOnlineIds(ids),
        onStatus: (st) => {
          setPresenceStatus(st);
          // P2-05: Clear stale live online set whenever the browser Fleet Presence channel disconnects.
          if (st === "disconnected") setLiveOnlineIds(null);
        },
      });
      return () => {
        setLiveOnlineIds(null);
        handle.dispose();
      };
    },
  );

  // P1-04: Send canonical `executable_change_acknowledged: true`!
  const handleApprove = (instanceId: string, artifact: BundleArtifact): void => {
    setStatusMessage(null);
    setMutationError(null);
    void approveHarnessArtifact(instanceId, {
      artifact_id: artifact.id,
      content_sha256: artifact.content_sha256,
      executable_change_acknowledged: true,
    }).then((res) => {
      if (res.ok) {
        setStatusMessage(`Approved executable artifact ${artifact.id}.`);
        load();
      } else {
        setMutationError(formatApiError(res.error, "Executable artifact approval rejected"));
      }
    });
  };

  const handleConsent = (proposal: MergeProposal): void => {
    setStatusMessage(null);
    setMutationError(null);
    void consentMergeProposal(proposal.proposal_id, {
      instance_id: proposal.instance_id,
      proposal_sha256: proposal.preview_sha256,
      consent: true,
    }).then((res) => {
      if (res.ok) {
        setStatusMessage(`Consented merge proposal ${proposal.proposal_id}.`);
        load();
      } else {
        setMutationError(formatApiError(res.error, "Merge consent rejected"));
      }
    });
  };

  return (
    <InstancesFleetView
      data={data()}
      loading={loading()}
      error={error()}
      statusMessage={statusMessage()}
      mutationError={mutationError()}
      presenceStatus={presenceStatus()}
      liveOnlineIds={liveOnlineIds()}
      currentUserId={user.id}
      onRefresh={() => load()}
      onApproveArtifact={handleApprove}
      onConsentProposal={handleConsent}
    />
  );
}
