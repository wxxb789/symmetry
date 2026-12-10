import type { JSX } from "@solidjs/web";
import { createMemo, createSignal, For, onSettled, Show, useContext } from "solid-js";
import { approveHarnessArtifact, consentMergeProposal, fetchFleet } from "../lib/portal-api.ts";
import type { BundleArtifact, FleetInstance, FleetResponse, MergeProposal } from "../lib/portal-schemas.ts";
import { Dialog, DialogClose, DialogSurface, createDialogController } from "../primitives/dialog.tsx";
import { SessionContext } from "../shell/session.tsx";
import { parseUnifiedDiff } from "../workroom/diff.ts";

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
          <For each={files()}>
            {(file) => (
              <div class="min-w-max">
                <For each={file.lines}>
                  {(line) => (
                    <div
                      class={[
                        "grid grid-cols-[32px_32px_1fr] px-sm",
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
            )}
          </For>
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
  readonly currentUserId: string;
  readonly onRefresh?: () => void;
  readonly onApproveArtifact: (instanceId: string, artifact: BundleArtifact) => void;
  readonly onConsentProposal: (proposal: MergeProposal) => void;
}

export function InstancesFleetView(props: InstancesFleetViewProps): JSX.Element {
  const [selectedInstanceId, setSelectedInstanceId] = createSignal<string | null>(null);
  const [inspectProposal, setInspectProposal] = createSignal<MergeProposal | null>(null);
  const diffDialog = createDialogController();

  const onlineCount = createMemo(() => (props.data?.instances ?? []).filter((i) => i.online).length);
  const offlineCount = createMemo(() => (props.data?.instances ?? []).length - onlineCount());
  const selectedInstance = createMemo<FleetInstance | null>(() => {
    const instances = props.data?.instances ?? [];
    return instances.find((i) => i.instance_id === selectedInstanceId()) ?? instances[0] ?? null;
  });
  const currentRevision = (): number | null => props.data?.current_bundle?.revision ?? null;

  return (
    <main class="flex min-w-0 flex-1 flex-col bg-canvas">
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
                class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary"
                onClick={() => refresh()()}
              >
                Refresh Fleet
              </button>
            )}
          </Show>
        </div>
      </header>

      <div class="min-h-0 flex-1 overflow-y-auto px-xl py-xl">
        <div class="mx-auto flex w-full max-w-[1040px] flex-col gap-2xl">
          <Show when={props.error}>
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
                    Active workstations and automation runners reporting harness status and capability matrices.
                  </p>
                </div>
                <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                  {String(onlineCount())} online · {String(offlineCount())} offline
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
                          const selected = (): boolean => selectedInstance()?.instance_id === inst.instance_id;
                          return (
                            <tr
                              class={[
                                "cursor-pointer transition-colors duration-spring ease-spring hover:bg-code-well",
                                { "bg-surface-float/60": selected() },
                              ]}
                              onClick={() => setSelectedInstanceId(inst.instance_id)}
                            >
                              <td class="px-lg py-md">
                                <div class="flex items-center gap-sm">
                                  <span
                                    class={[
                                      "size-1.5 shrink-0 rounded-full",
                                      inst.online ? "bg-emerald jewel-emerald breathe-pulse" : "bg-ink-muted",
                                    ]}
                                    aria-hidden="true"
                                  />
                                  <span class="font-medium text-on-surface">{inst.member_name}</span>
                                  <Show when={inst.instance_kind !== "member"}>
                                    <span class="rounded-xs bg-code-well px-xs font-mono text-mono-xs text-ink-secondary">{inst.instance_kind}</span>
                                  </Show>
                                </div>
                              </td>
                              <td class="px-lg py-md font-mono text-mono-xs text-on-surface">{inst.hostname}</td>
                              <td class="px-lg py-md font-mono text-mono-xs text-ink-secondary">
                                {inst.os} / {inst.arch}
                              </td>
                              <td class="px-lg py-md">
                                <div class="flex flex-wrap items-center gap-xs font-mono text-mono-xs text-ink-secondary">
                                  <For
                                    each={inst.harnesses}
                                    fallback={<span class="text-ink-secondary">No CLI probe reported</span>}
                                  >
                                    {(cli) => (
                                      <span class="rounded-xs bg-code-well px-xs py-0.5 text-on-surface">
                                        {cli.kind}
                                        <Show when={cli.transport}>
                                          {(t) => <span class="text-ink-secondary"> ({t()})</span>}
                                        </Show>
                                      </span>
                                    )}
                                  </For>
                                </div>
                              </td>
                              <td class="px-lg py-md text-right font-mono text-mono-xs tabular-nums">
                                <Show
                                  when={inst.drift_count === 0}
                                  fallback={
                                    <span class="inline-flex items-center gap-xs text-amber-ink">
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
                          );
                        }}
                      </For>
                    </tbody>
                  </table>
                </Show>
              </div>
            </section>

            {/* PER-INSTANCE HONEST CAPABILITY MATRIX & DRIFT PROVENANCE */}
            <Show when={selectedInstance()}>
              {(inst) => (
                <section aria-label="Selected instance diagnostics" class="grid grid-cols-1 gap-md lg:grid-cols-2">
                  <div class="flex flex-col gap-sm rounded bg-surface p-lg milled-bevel">
                    <div class="flex items-baseline justify-between gap-sm">
                      <h3 class="text-title-sm text-on-surface">CLI Capability Matrix · {inst().hostname}</h3>
                      <span class="font-mono text-mono-xs text-ink-secondary">honest probe</span>
                    </div>
                    <Show
                      when={inst().harnesses.length > 0}
                      fallback={<p class="text-body-sm text-ink-secondary">No capability matrix reported by this instance yet.</p>}
                    >
                      <table class="w-full border-collapse text-left font-mono text-mono-xs tabular-nums">
                        <thead>
                          <tr class="border-b border-hairline text-ink-secondary">
                            <th class="py-xs pr-sm font-medium">CLI</th>
                            <th class="py-xs pr-sm font-medium">Steer</th>
                            <th class="py-xs pr-sm font-medium">Readonly</th>
                            <th class="py-xs pr-sm font-medium">Approve</th>
                            <th class="py-xs font-medium">ccc</th>
                          </tr>
                        </thead>
                        <tbody class="divide-y divide-hairline">
                          <For each={inst().harnesses}>
                            {(cli) => (
                              <tr>
                                <td class="py-xs pr-sm text-on-surface">{cli.kind}</td>
                                <td class="py-xs pr-sm text-ink-secondary">{cli.steer_mode ?? "queue"}</td>
                                <td class={["py-xs pr-sm", cli.readonly_mode ? "text-emerald" : "text-ink-secondary"]}>{cli.readonly_mode ? "yes" : "no"}</td>
                                <td class={["py-xs pr-sm", cli.approval_bridge ? "text-emerald" : "text-ink-secondary"]}>{cli.approval_bridge ? "yes" : "no"}</td>
                                <td class={["py-xs", cli.ccc_switch ? "text-emerald" : "text-ink-secondary"]}>{cli.ccc_switch ? "yes" : "no"}</td>
                              </tr>
                            )}
                          </For>
                        </tbody>
                      </table>
                    </Show>
                  </div>

                  <div class="flex flex-col gap-sm rounded bg-surface p-lg milled-bevel">
                    <div class="flex items-baseline justify-between gap-sm">
                      <h3 class="text-title-sm text-on-surface">Sync &amp; Drift Provenance</h3>
                      <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                        {inst().manifest_sha256 ? `SHA ${inst().manifest_sha256?.slice(0, 8) ?? ""}` : "unreported"}
                      </span>
                    </div>
                    <Show
                      when={inst().provenance.length > 0}
                      fallback={<p class="text-body-sm text-ink-secondary">No provenance drift entries recorded for this instance.</p>}
                    >
                      <ul class="flex flex-col gap-xs font-mono text-mono-xs text-ink-secondary">
                        <For each={inst().provenance}>
                          {(entry) => (
                            <li class="flex items-baseline justify-between gap-sm rounded-xs bg-code-well px-sm py-xs">
                              <span class="truncate text-on-surface">{entry.target_path ?? entry.artifact_id ?? "artifact"}</span>
                              <span class="shrink-0 text-amber-ink">{entry.status ?? "drifted"}</span>
                            </li>
                          )}
                        </For>
                      </ul>
                    </Show>
                  </div>
                </section>
              )}
            </Show>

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

              {/* Pending Executable Approval Queue */}
              <Show when={(props.data?.pending_approvals ?? []).length > 0}>
                <div class="flex flex-col gap-xs rounded bg-amber-tint/70 p-md milled-bevel">
                  <p class="font-mono text-mono-xs uppercase text-amber-ink">Executable Skill / MCP Approval Queue</p>
                  <For each={props.data?.pending_approvals ?? []}>
                    {(artifact) => (
                      <div class="flex flex-wrap items-center justify-between gap-sm rounded-sm bg-surface p-sm milled-bevel">
                        <div class="min-w-0">
                          <p class="font-mono text-mono-xs text-on-surface">
                            {artifact.id} · {artifact.kind}
                          </p>
                          <p class="truncate font-mono text-mono-xs text-ink-secondary">{artifact.target_path}</p>
                        </div>
                        <button
                          type="button"
                          disabled={selectedInstance() === null}
                          class="inline-flex min-h-9 items-center rounded-sm bg-primary px-sm text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-50"
                          onClick={() => {
                            const inst = selectedInstance();
                            if (inst !== null) props.onApproveArtifact(inst.instance_id, artifact);
                          }}
                        >
                          Confirm &amp; Approve
                        </button>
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
                        <th class="px-lg py-sm text-right font-medium">State</th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-hairline text-body-sm">
                      <For each={props.data?.current_bundle?.artifacts ?? []}>
                        {(art) => (
                          <tr class="hover:bg-code-well">
                            <td class="px-lg py-sm font-mono text-mono-xs text-on-surface">{art.id}</td>
                            <td class="px-lg py-sm font-mono text-mono-xs text-ink-secondary">{art.kind}</td>
                            <td class="px-lg py-sm font-mono text-mono-xs text-ink-secondary">{art.scope}</td>
                            <td class="px-lg py-sm font-mono text-mono-xs text-ink-secondary">{art.target_path}</td>
                            <td class="px-lg py-sm text-right font-mono text-mono-xs">
                              <span class={art.approved ? "text-emerald" : "text-amber-ink"}>
                                {art.approved ? "approved" : "pending approval"}
                              </span>
                            </td>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  </table>
                </Show>
              </div>

              {/* Mixed-Config Merge Proposals */}
              <Show when={(props.data?.merge_proposals ?? []).length > 0}>
                <div class="flex flex-col gap-sm rounded bg-surface p-lg milled-bevel">
                  <h3 class="text-title-sm text-on-surface">Mixed-Config Merge Proposals</h3>
                  <ul class="divide-y divide-hairline">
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
                              class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary"
                              onClick={() => setInspectProposal(proposal)}
                            >
                              Inspect Diff
                            </button>
                          </div>
                        </li>
                      )}
                    </For>
                  </ul>
                </div>
              </Show>

              {/* Revision History */}
              <Show when={(props.data?.revisions ?? []).length > 0}>
                <div class="flex flex-col gap-sm rounded bg-surface p-lg milled-bevel">
                  <h3 class="text-title-sm text-on-surface">Bundle Revision History</h3>
                  <ul class="divide-y divide-hairline font-mono text-mono-xs tabular-nums">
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
                </div>
              </Show>
            </section>
          </Show>
        </div>
      </div>

      {/* Mixed-Config Merge Diff Modal */}
      <Dialog
        controller={diffDialog}
        open={inspectProposal() !== null}
        onOpenChange={(open: boolean) => {
          if (!open) setInspectProposal(null);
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
    </main>
  );
}

export default function InstancesPage(): JSX.Element {
  const user = useContext(SessionContext);
  const [data, setData] = createSignal<FleetResponse | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const [statusMessage, setStatusMessage] = createSignal<string | null>(null);

  const load = (signal?: AbortSignal): void => {
    setLoading(true);
    setError(null);
    void fetchFleet(signal).then((res) => {
      if (signal?.aborted) return;
      setLoading(false);
      if (res.ok) setData(res.data);
      else setError(res.error.kind === "http" ? `Failed to load fleet (HTTP ${String(res.error.status)}).` : "Control is unreachable.");
    });
  };

  onSettled(() => {
    const controller = new AbortController();
    load(controller.signal);
    return () => controller.abort();
  });

  const handleApprove = (instanceId: string, artifact: BundleArtifact): void => {
    setStatusMessage(null);
    void approveHarnessArtifact(instanceId, {
      artifact_id: artifact.id,
      content_sha256: artifact.content_sha256,
      acknowledge_executable_change: true,
    }).then((res) => {
      if (res.ok) {
        setStatusMessage(`Approved executable artifact ${artifact.id}.`);
        load();
      } else {
        setStatusMessage("Approval failed.");
      }
    });
  };

  const handleConsent = (proposal: MergeProposal): void => {
    setStatusMessage(null);
    void consentMergeProposal(proposal.proposal_id, {
      instance_id: proposal.instance_id,
      proposal_sha256: proposal.preview_sha256,
      consent: true,
    }).then((res) => {
      if (res.ok) {
        setStatusMessage(`Consented merge proposal ${proposal.proposal_id}.`);
        load();
      } else {
        setStatusMessage("Merge consent rejected.");
      }
    });
  };

  return (
    <InstancesFleetView
      data={data()}
      loading={loading()}
      error={error()}
      statusMessage={statusMessage()}
      currentUserId={user.id}
      onRefresh={() => load()}
      onApproveArtifact={handleApprove}
      onConsentProposal={handleConsent}
    />
  );
}
