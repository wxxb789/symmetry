import type { JSX } from "@solidjs/web";
import { createMemo, createSignal, For, Show } from "solid-js";
import {
  bindTaskWorktree,
  consentRelayTransfer,
  formatApiError,
  sendRelayInvite,
  type BindWorktreePayload,
} from "../lib/portal-api.ts";
import type { OwnedInstanceSummary, RelayTransferPreview, Teammate } from "../lib/portal-schemas.ts";
import type { FidelityReceiptView, StageEvidence } from "../lib/switch-receipt.ts";
import { uuidv7 } from "../lib/uuidv7.ts";
import type { CommandEntry } from "../lib/workroom-channel.ts";
import { Dialog, DialogClose, DialogSurface, DialogTrigger, createDialogController } from "../primitives/dialog.tsx";
import { profileLabel } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";

const AGENT_PROFILES = [
  { id: "codex", label: "Codex", transport: "RPC / App Server", ccc: true },
  { id: "claude_code", label: "Claude Code", transport: "PTY / Stream JSON", ccc: true },
  { id: "copilot", label: "Copilot", transport: "ACP / JSONL", ccc: false },
  { id: "omp", label: "OMP", transport: "RPC / Headless", ccc: true },
  { id: "pi", label: "Pi", transport: "RPC", ccc: true },
  { id: "opencode", label: "OpenCode", transport: "SQLite / CLI", ccc: true },
  { id: "dsh", label: "DSH", transport: "PTY", ccc: true },
  { id: "omo", label: "OMO", transport: "Constructed Context", ccc: false },
] as const;

function StagePill(props: { readonly label: string; readonly state: StageEvidence }): JSX.Element {
  const display = (): string => (props.state === "yes" ? "yes" : props.state === "no" ? "false" : "pending");
  return (
    <span
      class={[
        "inline-flex items-center gap-xs rounded-xs px-sm py-xs font-mono text-mono-xs milled-bevel",
        props.state === "yes"
          ? "bg-emerald-tint text-emerald"
          : props.state === "no"
            ? "bg-rose-tint text-rose"
            : "bg-surface text-ink-secondary",
      ]}
    >
      <span
        class={[
          "size-1.5 rounded-full",
          props.state === "yes" ? "bg-emerald" : props.state === "no" ? "bg-rose" : "bg-ink-muted",
        ]}
        aria-hidden="true"
      />
      {props.label}: {display()}
    </span>
  );
}

interface CorrelatedSwitchOutcome {
  readonly kind: "completed" | "resumed" | "aborted";
  readonly switchId: string;
  readonly receipt?: FidelityReceiptView;
  readonly error?: string | null;
}

function switchCommandMessage(cmd: CommandEntry | undefined, outcome: CorrelatedSwitchOutcome | null): string | null {
  if (cmd === undefined) return null;
  if (cmd.status === "pending") return "Waiting for Control to fence writer claim and issue abort…";
  if (cmd.status === "unknown") return "No reply from Control — switch initiation status is unknown. Retry re-checks with the same command ID.";
  if (cmd.status === "rejected") return `Switch rejected by Control: ${cmd.reason ?? "rejected"}.`;
  if (outcome !== null) {
    if (outcome.kind === "aborted") {
      return `Switch aborted${outcome.error ? `: ${outcome.error}` : "."}`;
    }
    if (outcome.kind === "resumed") {
      const resumed = outcome.receipt?.resumed;
      if (resumed === "yes") {
        return `Switch completed & resumed (${outcome.receipt?.observedNativeSessionId ?? "native session verified"}).`;
      }
      return "Switch completed — replacement writer launched without native resume (fell back to seeded context).";
    }
    return "Switch completed & target seeded — awaiting replacement writer native resume verification.";
  }
  return "Switch initiated — awaiting physical WaitStopped proof and target seeding.";
}

export function SwitchAgentDialog(props: {
  readonly source: WorkroomSource;
  readonly taskId?: string | null;
  readonly currentProfile: string | null;
  readonly ownerRunId: string | null;
  readonly isDriver: boolean;
  readonly latestReceipt: FidelityReceiptView | null;
}): JSX.Element {
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [target, setTarget] = createSignal<string>("codex");
  const [activeCmdId, setActiveCmdId] = createSignal<string | null>(null);

  const activeCommand = createMemo(() => {
    const id = activeCmdId();
    if (id === null) return props.source.view.commands().findLast((c) => c.kind === "switch_agent");
    return props.source.view.commands().find((c) => c.clientMsgId === id);
  });

  // Switch progress comes from the room projection and stays independent of the history window.
  const activeSwitchId = createMemo<string | null>(() => {
    const cmd = activeCommand();
    if (cmd?.switchId) return cmd.switchId;
    return null;
  });

  const correlatedOutcome = createMemo<CorrelatedSwitchOutcome | null>(() => {
    const sid = activeSwitchId();
    if (sid === null) return null;
    const progress = props.source.view.switchProgress().get(sid);
    if (progress === undefined || progress.status === "initiated") return null;
    if (progress.status === "aborted") {
      return { kind: "aborted", switchId: sid, error: progress.error ?? null };
    }
    return {
      kind: progress.status,
      switchId: sid,
      ...(progress.receipt == null ? {} : { receipt: progress.receipt }),
    };
  });

  // P1-05: When an active `switch_id` is in flight without its own receipt yet, NEVER fall back
  // to an unrelated earlier switch's receipt!
  const displayedReceipt = createMemo(() => {
    const sid = activeSwitchId();
    if (sid !== null) {
      return correlatedOutcome()?.receipt ?? null;
    }
    return props.latestReceipt;
  });

  const actionable = (): boolean => props.isDriver && props.ownerRunId !== null;
  const disabledReason = (): string | null => {
    if (!props.isDriver) return "Only the current task driver can initiate a same-worktree switch.";
    if (props.ownerRunId === null) return "No active writer run holds the worktree claim to drain and switch.";
    return null;
  };

  const submit = (): void => {
    const current = activeCommand();
    if (current?.status === "pending") return;
    if (current?.status === "unknown") {
      props.source.send(current.kind, current.payload, current.clientMsgId);
      return;
    }
    const ownerRunId = props.ownerRunId;
    const driver = props.source.view.driver();
    if (ownerRunId === null || !props.isDriver) return;
    const boundTask = props.taskId ?? props.source.taskId ?? null;
    const cmdId = props.source.send("switch_agent", {
      ...(boundTask === null ? {} : { task_id: boundTask }),
      from_run_id: ownerRunId,
      to_agent_profile: target(),
      expected_driver_revision: driver?.driver_revision ?? 1,
    });
    setActiveCmdId(cmdId);
  };

  return (
    <Dialog controller={controller} open={open()} onOpenChange={setOpen}>
      <DialogTrigger class="inline-flex h-7 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary">
        Switch Agent
      </DialogTrigger>
      <DialogSurface
        title="Same-worktree agent switch"
        description="Drains the active writer with physical WaitStopped proof, then seeds the target harness in the same Git worktree."
      >
        <div class="flex flex-col gap-md">
          <div class="flex flex-wrap items-center justify-between gap-xs rounded-sm bg-code-well px-md py-xs font-mono text-mono-xs text-ink-secondary">
            <span>Writer run: {props.ownerRunId ? props.ownerRunId.slice(0, 12) : "none"}</span>
            <span>Driver rev: {String(props.source.view.driver()?.driver_revision ?? 0)}</span>
          </div>

          <fieldset class="flex flex-col gap-xs">
            <legend class="mb-xs text-label-xs uppercase text-ink-secondary">Target harness profile</legend>
            <div class="grid grid-cols-1 gap-xs sm:grid-cols-2">
              <For each={AGENT_PROFILES}>
                {(profile) => (
                  <label
                    class={[
                      "flex min-h-9 cursor-pointer items-center justify-between gap-sm rounded-sm px-md py-xs text-label-sm milled-bevel",
                      target() === profile.id ? "bg-surface-float text-on-surface border-primary" : "bg-surface text-ink-secondary hover:text-on-surface",
                    ]}
                  >
                    <span class="flex items-center gap-sm">
                      <input
                        type="radio"
                        name="switch-target"
                        value={profile.id}
                        checked={target() === profile.id}
                        onChange={() => setTarget(profile.id)}
                      />
                      <span class="font-medium text-on-surface">{profile.label}</span>
                    </span>
                    <span class="font-mono text-mono-xs text-ink-secondary">{profile.ccc ? "ccc" : "context"}</span>
                  </label>
                )}
              </For>
            </div>
          </fieldset>

          <Show when={displayedReceipt()}>
            {(receipt) => (
              <div class="flex flex-col gap-sm rounded bg-code-well p-md milled-bevel">
                <div class="flex items-baseline justify-between gap-sm">
                  <span class="text-label-xs uppercase text-ink-secondary">Latest Fidelity Receipt</span>
                  <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                    {receipt().toProfile ? profileLabel(receipt().toProfile) : "unknown target"}
                  </span>
                </div>
                <div class="flex flex-wrap gap-xs">
                  <StagePill label="converted" state={receipt().converted} />
                  <StagePill label="installed" state={receipt().installed} />
                  <StagePill label="loaded" state={receipt().loaded} />
                  <StagePill label="resumed" state={receipt().resumed} />
                </div>
                <Show when={receipt().observedNativeSessionId}>
                  {(sid) => <p class="font-mono text-mono-xs text-emerald">Observed native session: {sid()}</p>}
                </Show>
                <Show
                  when={receipt().losses.length > 0}
                  fallback={<p class="font-mono text-mono-xs text-ink-secondary">No itemized conversion losses reported.</p>}
                >
                  <ul class="flex flex-col gap-xs font-mono text-mono-xs text-amber-ink">
                    <For each={receipt().losses}>{(loss) => <li>• {loss}</li>}</For>
                  </ul>
                </Show>
              </div>
            )}
          </Show>

          <Show when={disabledReason()}>
            {(reason) => <p class="text-label-sm text-ink-secondary">{reason()}</p>}
          </Show>

          <Show when={switchCommandMessage(activeCommand(), correlatedOutcome())}>
            {(msg) => (
              <p
                role={activeCommand()?.status === "rejected" || correlatedOutcome()?.kind === "aborted" ? "alert" : "status"}
                class={[
                  "rounded-xs px-sm py-xs text-label-sm",
                  activeCommand()?.status === "rejected" || correlatedOutcome()?.kind === "aborted"
                    ? "bg-rose-tint text-rose"
                    : "bg-surface-float text-on-surface",
                ]}
              >
                {msg()}
              </p>
            )}
          </Show>

          <div class="flex items-center justify-end gap-sm pt-xs">
            <DialogClose class="inline-flex min-h-9 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel hover:text-on-surface">
              Close
            </DialogClose>
            <button
              type="button"
              disabled={(!actionable() && activeCommand()?.status !== "unknown") || activeCommand()?.status === "pending"}
              class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-50"
              onClick={submit}
            >
              {activeCommand()?.status === "pending"
                ? "Draining…"
                : activeCommand()?.status === "unknown"
                  ? "Retry Switch"
                  : `Drain & Switch (${props.currentProfile ? profileLabel(props.currentProfile) : "Writer"} → ${profileLabel(target())})`}
            </button>
          </div>
        </div>
      </DialogSurface>
    </Dialog>
  );
}

interface ManifestFileEntry {
  readonly path: string;
  readonly bytes: number | null;
  readonly mode: string | null;
  readonly blobOid: string | null;
}

interface ParsedManifest {
  readonly valid: boolean;
  readonly isEmptyValid: boolean;
  readonly entries: readonly ManifestFileEntry[];
  readonly totalBytes: number;
}

// P2-04: Decode Control/daemon's REAL snapshot manifest shape:
// `{ entries: [{ path, size, mode, blob_oid }], total_bytes }` (with fallback to legacy `files`).
// Distinguish a valid zero-file manifest (`entries: []`, `total_bytes === 0`) from malformed/missing manifests!
function parseSnapshotManifest(manifest: Readonly<Record<string, unknown>>): ParsedManifest {
  const declaredTotal =
    typeof manifest["total_bytes"] === "number" && Number.isFinite(manifest["total_bytes"]) && manifest["total_bytes"] >= 0
      ? manifest["total_bytes"]
      : null;
  const hasEntriesArray = Array.isArray(manifest["entries"]);
  const hasFilesArray = Array.isArray(manifest["files"]);
  const raw = hasEntriesArray ? manifest["entries"] : hasFilesArray ? manifest["files"] : null;
  // Accept already-staged zero-file manifests serialized by earlier daemons (`entries: null, total_bytes: 0`),
  // while continuing to reject missing/malformed manifests such as `{}`.
  if (raw === null && declaredTotal === 0 && "entries" in manifest && manifest["entries"] === null) {
    return { valid: true, isEmptyValid: true, entries: [], totalBytes: 0 };
  }
  if (!Array.isArray(raw)) {
    return { valid: false, isEmptyValid: false, entries: [], totalBytes: 0 };
  }
  const entries: ManifestFileEntry[] = [];
  let computedBytes = 0;
  for (const item of raw) {
    if (typeof item === "string") {
      entries.push({ path: item, bytes: null, mode: null, blobOid: null });
    } else if (typeof item === "object" && item !== null) {
      const rec = item as Record<string, unknown>;
      const path = typeof rec["path"] === "string" ? rec["path"] : typeof rec["name"] === "string" ? rec["name"] : null;
      const bytes =
        typeof rec["size"] === "number"
          ? rec["size"]
          : typeof rec["bytes"] === "number"
            ? rec["bytes"]
            : typeof rec["byte_size"] === "number"
              ? rec["byte_size"]
              : null;
      const mode = typeof rec["mode"] === "string" && rec["mode"] !== "" ? rec["mode"] : null;
      const blobOid = typeof rec["blob_oid"] === "string" && rec["blob_oid"] !== "" ? rec["blob_oid"] : null;
      if (path !== null) {
        entries.push({ path, bytes, mode, blobOid });
        if (bytes !== null) computedBytes += bytes;
      } else {
        return { valid: false, isEmptyValid: false, entries: [], totalBytes: 0 };
      }
    } else {
      return { valid: false, isEmptyValid: false, entries: [], totalBytes: 0 };
    }
  }
  if (entries.length === 0) {
    // Valid zero-file manifest requires explicit `entries: []` (or `files: []`) AND `total_bytes === 0`!
    const isEmptyValid = declaredTotal === 0;
    return { valid: isEmptyValid, isEmptyValid, entries: [], totalBytes: 0 };
  }
  return { valid: true, isEmptyValid: false, entries, totalBytes: declaredTotal ?? computedBytes };
}

function formatBytes(bytes: number | null): string {
  if (bytes === null) return "—";
  if (bytes < 1024) return `${String(bytes)} B`;
  return `${(bytes / 1024).toFixed(1)} KiB`;
}

export function BindWorktreeDialog(props: {
  readonly taskId: string | null;
  readonly driverRevision: number;
  readonly isDriver: boolean;
  readonly ownedInstances: readonly OwnedInstanceSummary[];
  readonly onBound?: () => void;
}): JSX.Element {
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [selectedInstanceId, setSelectedInstanceId] = createSignal("");
  const [selectedLocalId, setSelectedLocalId] = createSignal("");
  const [busy, setBusy] = createSignal(false);
  const [status, setStatus] = createSignal<string | null>(null);
  const [error, setError] = createSignal<string | null>(null);
  const [pending, setPending] = createSignal<{
    readonly cmdId: string;
    readonly payload: BindWorktreePayload;
  } | null>(null);

  const availableInstances = createMemo(() => props.ownedInstances.filter((instance) => instance.worktrees.length > 0));
  const currentInstanceId = createMemo(() => {
    const chosen = selectedInstanceId();
    return availableInstances().some((instance) => instance.instance_id === chosen)
      ? chosen
      : (availableInstances()[0]?.instance_id ?? "");
  });
  const currentInstance = createMemo(() =>
    availableInstances().find((instance) => instance.instance_id === currentInstanceId()),
  );
  const worktrees = createMemo(() => currentInstance()?.worktrees ?? []);
  const currentLocalId = createMemo(() => {
    const chosen = selectedLocalId();
    return worktrees().some((worktree) => worktree.local_worktree_id === chosen)
      ? chosen
      : (worktrees()[0]?.local_worktree_id ?? "");
  });
  const currentWorktree = createMemo(() =>
    worktrees().find((worktree) => worktree.local_worktree_id === currentLocalId()),
  );
  const disabledReason = (): string | null => {
    if (!props.isDriver) return "Only the current task driver can bind a worktree.";
    if (availableInstances().length === 0) return "No registered worktrees on your enrolled instances.";
    return null;
  };
  const canSubmit = (): boolean =>
    props.taskId !== null && props.isDriver && currentInstance() !== undefined && currentWorktree() !== undefined && !busy();

  const submit = async (): Promise<void> => {
    const taskId = props.taskId;
    const instance = currentInstance();
    const worktree = currentWorktree();
    if (taskId === null || instance === undefined || worktree === undefined || !props.isDriver) return;
    const unresolved = pending();
    const cmdId = unresolved?.cmdId ?? uuidv7();
    const payload: BindWorktreePayload = unresolved?.payload ?? {
      instance_id: instance.instance_id,
      local_worktree_id: worktree.local_worktree_id,
      expected_driver_revision: props.driverRevision,
      client_command_id: cmdId,
    };
    if (unresolved === null) setPending({ cmdId, payload });
    setBusy(true);
    setError(null);
    setStatus("Binding worktree…");
    const res = await bindTaskWorktree(taskId, payload);
    setBusy(false);
    if (res.ok) {
      setPending(null);
      const label = worktree.display_path ?? worktree.local_worktree_id.slice(0, 12);
      setStatus(`Bound ${label} on ${instance.hostname}${res.data.replayed ? " (replayed)" : ""}.`);
      props.onBound?.();
    } else {
      if (res.error.kind === "http" && res.error.status < 500) setPending(null);
      setStatus(null);
      setError(formatApiError(res.error, "Worktree Bind rejected"));
    }
  };

  return (
    <Dialog controller={controller} open={open()} onOpenChange={setOpen}>
      <DialogTrigger class="inline-flex h-7 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary">
        Bind Worktree
      </DialogTrigger>
      <DialogSurface
        title="Bind Task to a registered worktree"
        description="The current driver selects an enrolled instance they own and one of its registered checkouts. Admission refuses unbound writers; Snapshot Relay is the only rebind path."
      >
        <div class="flex flex-col gap-md">
          <div class="flex flex-wrap items-center justify-between gap-xs rounded-sm bg-code-well px-md py-xs font-mono text-mono-xs text-ink-secondary">
            <span>Task: {props.taskId ? props.taskId.slice(0, 12) : "unavailable"}</span>
            <span>Driver rev: {String(props.driverRevision)}</span>
          </div>

          <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
            Enrolled instance
            <select
              aria-label="Enrolled instance"
              value={currentInstanceId()}
              disabled={availableInstances().length === 0}
              class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
              onChange={(e) => {
                setSelectedInstanceId(e.currentTarget.value);
                setSelectedLocalId("");
                setPending(null);
                setError(null);
              }}
            >
              <For each={availableInstances()}>
                {(instance) => (
                  <option value={instance.instance_id}>
                    {instance.hostname} ({String(instance.worktrees.length)} worktree{instance.worktrees.length === 1 ? "" : "s"})
                  </option>
                )}
              </For>
            </select>
          </label>

          <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
            Registered worktree
            <select
              aria-label="Registered worktree"
              value={currentLocalId()}
              disabled={worktrees().length === 0}
              class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
              onChange={(e) => {
                setSelectedLocalId(e.currentTarget.value);
                setPending(null);
                setError(null);
              }}
            >
              <For each={worktrees()}>
                {(worktree) => (
                  <option value={worktree.local_worktree_id}>
                    {worktree.display_path ?? worktree.local_worktree_id.slice(0, 12)}
                  </option>
                )}
              </For>
            </select>
          </label>

          <Show when={disabledReason()}>
            {(reason) => <p class="text-label-sm text-ink-secondary">{reason()}</p>}
          </Show>
          <Show when={status()}>
            {(msg) => (
              <p role="status" class="rounded-xs bg-surface-float px-sm py-xs text-label-sm text-emerald">
                {msg()}
              </p>
            )}
          </Show>
          <Show when={error()}>
            {(msg) => (
              <p role="alert" class="rounded-xs bg-rose-tint px-sm py-xs text-label-sm text-rose">
                {msg()}
              </p>
            )}
          </Show>

          <div class="flex items-center justify-end gap-sm pt-xs">
            <DialogClose class="inline-flex min-h-9 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel hover:text-on-surface">
              Close
            </DialogClose>
            <button
              type="button"
              disabled={!canSubmit()}
              class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-50"
              onClick={() => void submit()}
            >
              {busy() ? "Binding…" : "Bind Selected Worktree"}
            </button>
          </div>
        </div>
      </DialogSurface>
    </Dialog>
  );
}

export function RelayDialog(props: {
  readonly source: WorkroomSource;
  readonly hostHostname: string | null;
  readonly teammates: readonly Teammate[];
  readonly ownedInstances?: readonly OwnedInstanceSummary[];
  readonly transfers: readonly RelayTransferPreview[];
  readonly isDriver: boolean;
  readonly onConsented?: () => void;
}): JSX.Element {
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [selectedUserId, setSelectedUserId] = createSignal("");
  const [handoffNote, setHandoffNote] = createSignal("");
  const [invitePendingCmdId, setInvitePendingCmdId] = createSignal<string | null>(null);
  const [inviteStatus, setInviteStatus] = createSignal<string | null>(null);
  const [inviteError, setInviteError] = createSignal<string | null>(null);
  const [inviteBusy, setInviteBusy] = createSignal(false);

  const [transferStatus, setTransferStatus] = createSignal<string | null>(null);
  const [transferError, setTransferError] = createSignal<string | null>(null);
  const [transferBusy, setTransferBusy] = createSignal(false);

  const sendInPlaceHandoff = async (): Promise<void> => {
    const targetUserId = selectedUserId().trim();
    if (targetUserId === "") {
      setInviteError("Select a teammate before sending an in-place relay invitation.");
      return;
    }
    const cmdId = invitePendingCmdId() ?? uuidv7();
    setInvitePendingCmdId(cmdId);
    setInviteBusy(true);
    setInviteError(null);
    setInviteStatus("Sending durable relay invitation…");
    const res = await sendRelayInvite(props.source.workroomId, {
      target_user_id: targetUserId,
      ...(handoffNote().trim() === "" ? {} : { note: handoffNote().trim() }),
      client_command_id: cmdId,
    });
    setInviteBusy(false);
    if (res.ok) {
      setInvitePendingCmdId(null);
      setHandoffNote("");
      setInviteStatus(
        `Invited ${res.data.invited_display_name} (event #${String(res.data.event_seq)}). Driver authority remains unchanged until they run Take Driver.`,
      );
    } else {
      setInviteStatus(null);
      setInviteError(formatApiError(res.error, "Relay invitation failed"));
    }
  };

  const approveTransfer = async (transfer: RelayTransferPreview): Promise<void> => {
    setTransferBusy(true);
    setTransferError(null);
    setTransferStatus("Submitting candidate-bound consent…");
    const result = await consentRelayTransfer(transfer.transfer_id, {
      candidate_oid: transfer.candidate_oid,
      file_manifest_sha256: transfer.file_manifest_sha256,
      target_instance_id: transfer.target_instance_id,
    });
    setTransferBusy(false);
    if (result.ok) {
      setTransferStatus(
        `Consent recorded for ${transfer.candidate_oid.slice(0, 12)}. Host checkout and rebinding occur only after target daemon readback verification.`,
      );
      props.onConsented?.();
    } else {
      setTransferStatus(null);
      setTransferError(formatApiError(result.error, "Transfer consent rejected"));
    }
  };

  return (
    <Dialog controller={controller} open={open()} onOpenChange={setOpen}>
      <DialogTrigger class="inline-flex h-7 items-center rounded-sm bg-surface-float px-sm py-xs text-label-sm text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary">
        Relay
      </DialogTrigger>
      <DialogSurface
        title="In-place human relay & worktree transfer"
        description="Invite a teammate for zero-Git-movement in-place collaboration, or review and consent to a scanned candidate_oid snapshot transfer."
      >
        <div class="flex flex-col gap-lg">
          <section class="flex flex-col gap-sm rounded bg-surface p-md milled-bevel">
            <div class="flex items-baseline justify-between gap-sm">
              <h3 class="text-label-sm font-semibold text-on-surface">1. In-Place Web Relay (0 ms Git movement)</h3>
              <span class="font-mono text-mono-xs text-ink-secondary">{props.hostHostname ?? "host worktree"}</span>
            </div>
            <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
              Invite teammate (targeted by durable user ID — does not transfer driver seat)
              <select
                aria-label="Teammate to invite"
                value={selectedUserId()}
                class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
                onChange={(e) => {
                  setSelectedUserId(e.currentTarget.value);
                  setInvitePendingCmdId(null);
                }}
              >
                <option value="">Select teammate…</option>
                <For each={props.teammates}>
                  {(member) => (
                    <option value={member.id}>
                      {member.display_name}
                      {member.email ? ` (${member.email})` : ""}
                    </option>
                  )}
                </For>
              </select>
            </label>
            <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
              Handoff context
              <textarea
                rows="2"
                value={handoffNote()}
                placeholder="Keep dirty edits and finish worktree lock tests…"
                class="rounded-sm border border-hairline bg-canvas p-sm text-body-sm text-on-surface"
                onInput={(e) => {
                  setHandoffNote(e.currentTarget.value);
                  setInvitePendingCmdId(null);
                }}
              />
            </label>
            <Show when={inviteStatus()}>{(msg) => <p role="status" class="text-label-sm text-emerald">{msg()}</p>}</Show>
            <Show when={inviteError()}>{(msg) => <p role="alert" class="text-label-sm text-rose">{msg()}</p>}</Show>
            <div class="flex justify-end">
              <button
                type="button"
                disabled={inviteBusy() || selectedUserId() === ""}
                class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-50"
                onClick={() => void sendInPlaceHandoff()}
              >
                {inviteBusy() ? "Inviting…" : invitePendingCmdId() !== null ? "Retry Invite" : "Send In-Place Invite"}
              </button>
            </div>
          </section>

          <section class="flex flex-col gap-sm rounded bg-code-well p-md milled-bevel">
            <h3 class="text-label-sm font-semibold text-on-surface">2. Pull Snapshot Consent (Candidate-Bound Preview)</h3>
            <Show
              when={props.transfers.length > 0}
              fallback={
                <p class="text-body-sm text-ink-secondary">
                  No staged snapshot candidate yet. Run daemon staging on the host workstation to inspect a scrubbed <code class="font-mono text-mono-xs">candidate_oid</code> preview here.
                </p>
              }
            >
              <For each={props.transfers}>
                {(transfer) => {
                  const parsed = parseSnapshotManifest(transfer.manifest);
                  const files = parsed.entries;
                  const totalBytes = parsed.totalBytes;
                  return (
                    <div class="flex flex-col gap-sm rounded-sm border border-hairline bg-surface p-sm">
                      <div class="flex flex-wrap items-baseline justify-between gap-sm font-mono text-mono-xs tabular-nums">
                        <span class="text-primary">OID {transfer.candidate_oid.slice(0, 12)}</span>
                        <span class="text-ink-secondary">
                          state: {transfer.state}
                          {transfer.expires_at ? ` · expires ${transfer.expires_at}` : ""}
                        </span>
                      </div>
                      <p class="break-all font-mono text-mono-xs text-ink-secondary">
                        manifest sha256: {transfer.file_manifest_sha256}
                      </p>
                      <div class="flex flex-col gap-xs rounded-xs bg-code-well p-xs font-mono text-mono-xs">
                        <div class="flex items-baseline justify-between text-ink-secondary">
                          <span>
                            {parsed.isEmptyValid
                              ? "0 files (empty worktree delta, 0 B)"
                              : parsed.valid
                                ? `Candidate manifest (${String(files.length)} files)`
                                : "Malformed or missing candidate manifest"}
                          </span>
                          <span class="tabular-nums">
                            {parsed.isEmptyValid ? "0 B" : parsed.valid ? formatBytes(totalBytes) : "invalid"}
                          </span>
                        </div>
                        <Show
                          when={files.length > 0}
                          fallback={
                            <p class={parsed.isEmptyValid ? "text-ink-secondary" : "text-rose"}>
                              {parsed.isEmptyValid
                                ? "0 files (empty worktree delta, 0 B) — valid empty candidate."
                                : "Manifest is missing required entries/total_bytes metadata and cannot be consented."}
                            </p>
                          }
                        >
                          <ul class="max-h-32 overflow-y-auto divide-y divide-hairline">
                            <For each={files}>
                              {(file) => (
                                <li class="flex items-baseline justify-between gap-sm py-0.5">
                                  <span class="min-w-0 truncate text-on-surface">
                                    {file.path}
                                    <Show when={file.mode !== null}>
                                      <span class="ml-xs text-ink-secondary">({file.mode})</span>
                                    </Show>
                                  </span>
                                  <span class="shrink-0 tabular-nums text-ink-secondary">
                                    {file.blobOid !== null ? `${file.blobOid.slice(0, 8)} · ` : ""}
                                    {formatBytes(file.bytes)}
                                  </span>
                                </li>
                              )}
                            </For>
                          </ul>
                        </Show>
                      </div>
                      <Show when={transfer.excluded_paths.length > 0}>
                        <div class="rounded-xs bg-amber-tint/50 p-xs font-mono text-mono-xs text-amber-ink">
                          <p>Excluded paths ({String(transfer.excluded_paths.length)}):</p>
                          <ul class="mt-0.5 max-h-24 overflow-y-auto">
                            <For each={transfer.excluded_paths}>{(path) => <li class="truncate">• {path}</li>}</For>
                          </ul>
                        </div>
                      </Show>
                      <div class="flex flex-col gap-xs rounded-xs bg-code-well px-sm py-xs text-label-xs text-ink-secondary">
                        <div class="flex flex-wrap items-baseline justify-between gap-sm">
                          <span>Bound destination instance</span>
                          <span class="font-mono text-mono-xs text-on-surface">
                            {transfer.target_hostname ?? transfer.target_instance_id.slice(0, 8)} ({transfer.target_instance_id.slice(0, 8)})
                          </span>
                        </div>
                        <div class="flex flex-wrap items-baseline justify-between gap-sm">
                          <span>Destination owner</span>
                          <span class="font-mono text-mono-xs text-on-surface">{transfer.target_owner_name ?? "staged owner"}</span>
                        </div>
                        <p class="text-ink-secondary">
                          Bound to this staged tuple. To transfer to a different instance, stage a new candidate for that destination first.
                        </p>
                      </div>
                      <div class="flex items-center justify-between gap-sm pt-xs">
                        <span class="text-label-xs text-ink-secondary">
                          Consent authorizes this exact OID/manifest/target tuple; daemon checkout &amp; rebind follow separately.
                        </span>
                        <button
                          type="button"
                          disabled={!props.isDriver || transferBusy() || transfer.state !== "staged" || !parsed.valid}
                          class="inline-flex min-h-9 shrink-0 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary disabled:opacity-50"
                          onClick={() => void approveTransfer(transfer)}
                        >
                          {transfer.state === "consented" ? "Consented (awaiting checkout)" : "Record Consent"}
                        </button>
                      </div>
                    </div>
                  );
                }}
              </For>
            </Show>
            <Show when={transferStatus()}>{(msg) => <p role="status" class="text-label-sm text-emerald">{msg()}</p>}</Show>
            <Show when={transferError()}>{(msg) => <p role="alert" class="text-label-sm text-rose">{msg()}</p>}</Show>
          </section>

          <div class="flex justify-end">
            <DialogClose class="inline-flex min-h-9 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel hover:text-on-surface">
              Close
            </DialogClose>
          </div>
        </div>
      </DialogSurface>
    </Dialog>
  );
}
