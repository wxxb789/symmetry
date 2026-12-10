import type { JSX } from "@solidjs/web";
import { createSignal, For, Show } from "solid-js";
import type { RelayTransferPreview, Teammate } from "../lib/portal-schemas.ts";
import { consentRelayTransfer } from "../lib/portal-api.ts";
import { Dialog, DialogClose, DialogSurface, DialogTrigger, createDialogController } from "../primitives/dialog.tsx";
import { profileLabel } from "./rows.tsx";
import type { WorkroomSource } from "./source.ts";

const AGENT_PROFILES = [
  { id: "codex", label: "Codex", transport: "RPC / App Server", ccc: true },
  { id: "claude_code", label: "Claude Code", transport: "PTY / Stream JSON", ccc: true },
  { id: "omp", label: "OMP", transport: "RPC / Headless", ccc: true },
  { id: "pi", label: "Pi", transport: "RPC", ccc: true },
  { id: "opencode", label: "OpenCode", transport: "SQLite / CLI", ccc: true },
  { id: "dsh", label: "DSH", transport: "PTY", ccc: true },
  { id: "omo", label: "OMO", transport: "Constructed Context", ccc: false },
] as const;

export interface FidelityReceiptView {
  readonly fromProfile: string;
  readonly toProfile: string;
  readonly converted: boolean;
  readonly installed: boolean;
  readonly loaded: boolean;
  readonly resumed: boolean;
  readonly turnsConverted: string;
  readonly turnsTotal: string;
  readonly losses: readonly { readonly key: string; readonly count: string }[];
}

export function extractFidelityReceipt(payload: Readonly<Record<string, unknown>>): FidelityReceiptView {
  const fromProfile = typeof payload["from_profile"] === "string" ? payload["from_profile"] : "claude_code";
  const toProfile = typeof payload["to_profile"] === "string" ? payload["to_profile"] : "codex";
  const turnsConverted = typeof payload["turns_converted"] === "number" ? String(payload["turns_converted"]) : "?";
  const turnsTotal = typeof payload["turns_total"] === "number" ? String(payload["turns_total"]) : "?";
  const lossesRaw = typeof payload["losses"] === "object" && payload["losses"] !== null ? (payload["losses"] as Record<string, unknown>) : {};
  const losses = Object.entries(lossesRaw)
    .filter(([, value]) => typeof value === "number" || typeof value === "boolean" || typeof value === "string")
    .map(([key, value]) => ({ key, count: String(value) }));
  return {
    fromProfile,
    toProfile,
    converted: payload["converted"] === true || turnsConverted !== "?",
    installed: payload["installed"] === true || turnsConverted !== "?",
    loaded: payload["loaded"] === true || turnsConverted !== "?",
    resumed: payload["resumed"] === true,
    turnsConverted,
    turnsTotal,
    losses,
  };
}

function StagePill(props: { readonly label: string; readonly done: boolean }): JSX.Element {
  return (
    <span
      class={[
        "inline-flex items-center gap-xs rounded-xs px-sm py-xs font-mono text-mono-xs milled-bevel",
        props.done ? "bg-emerald-tint text-emerald" : "bg-surface text-ink-secondary",
      ]}
    >
      <span class={["size-1.5 rounded-full", props.done ? "bg-emerald" : "bg-ink-muted"]} aria-hidden="true" />
      {props.label}
    </span>
  );
}

export function SwitchAgentDialog(props: {
  readonly source: WorkroomSource;
  readonly currentProfile: string;
  readonly latestReceipt: FidelityReceiptView | null;
}): JSX.Element {
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [target, setTarget] = createSignal<string>("codex");
  const [notice, setNotice] = createSignal<string | null>(null);

  const submit = (): void => {
    const driver = props.source.view.driver();
    props.source.send("switch_agent", {
      to_agent_profile: target(),
      expected_driver_revision: driver?.driver_revision ?? 0,
    });
    setNotice(`Switch requested → ${profileLabel(target())}. Awaiting WaitStopped proof before seeding.`);
    setOpen(false);
  };

  return (
    <Dialog controller={controller} open={open()} onOpenChange={setOpen}>
      <DialogTrigger class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary">
        Switch Agent
      </DialogTrigger>
      <DialogSurface
        title="Same-worktree agent switch"
        description="Drains the active writer with physical WaitStopped proof, then seeds the target harness in the same Git worktree."
      >
        <div class="flex flex-col gap-md">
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

          <Show when={props.latestReceipt}>
            {(receipt) => (
              <div class="flex flex-col gap-sm rounded bg-code-well p-md milled-bevel">
                <div class="flex items-baseline justify-between gap-sm">
                  <span class="text-label-xs uppercase text-ink-secondary">Latest Fidelity Receipt</span>
                  <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                    {profileLabel(receipt().fromProfile)} → {profileLabel(receipt().toProfile)} · {receipt().turnsConverted}/{receipt().turnsTotal} turns
                  </span>
                </div>
                <div class="flex flex-wrap gap-xs">
                  <StagePill label="converted" done={receipt().converted} />
                  <StagePill label="installed" done={receipt().installed} />
                  <StagePill label="loaded" done={receipt().loaded} />
                  <StagePill label="resumed" done={receipt().resumed} />
                </div>
                <Show
                  when={receipt().losses.length > 0}
                  fallback={<p class="font-mono text-mono-xs text-ink-secondary">No itemized conversion losses recorded.</p>}
                >
                  <ul class="flex flex-wrap gap-sm font-mono text-mono-xs tabular-nums text-amber-ink">
                    <For each={receipt().losses}>{(loss) => <li>{loss.key}: {loss.count}</li>}</For>
                  </ul>
                </Show>
              </div>
            )}
          </Show>

          <Show when={notice()}>{(msg) => <p role="status" class="text-label-sm text-ink-secondary">{msg()}</p>}</Show>

          <div class="flex items-center justify-end gap-sm pt-xs">
            <DialogClose class="inline-flex min-h-9 items-center rounded-sm bg-surface px-md text-label-sm text-ink-secondary milled-bevel hover:text-on-surface">
              Cancel
            </DialogClose>
            <button
              type="button"
              class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen"
              onClick={submit}
            >
              Drain &amp; Switch ({profileLabel(props.currentProfile)} → {profileLabel(target())})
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
  readonly transfers: readonly RelayTransferPreview[];
  readonly isDriver: boolean;
  readonly onConsented?: () => void;
}): JSX.Element {
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [selectedTeammate, setSelectedTeammate] = createSignal("");
  const [handoffNote, setHandoffNote] = createSignal("");
  const [status, setStatus] = createSignal<string | null>(null);
  const [busy, setBusy] = createSignal(false);

  const sendInPlaceHandoff = (): void => {
    const handle = selectedTeammate().trim();
    const note = handoffNote().trim();
    if (handle === "" && note === "") return;
    const mention = handle === "" ? "" : `@${handle.replace(/^@/, "")} `;
    props.source.send("post_message", { body: `${mention}${note || "Handing off driver seat in-place (worktree intact)."}` });
    setHandoffNote("");
    setStatus(`Posted in-place relay invitation${handle === "" ? "" : ` for @${handle}`}.`);
  };

  const approveTransfer = async (transfer: RelayTransferPreview): Promise<void> => {
    setBusy(true);
    setStatus(null);
    const result = await consentRelayTransfer(transfer.transfer_id, {
      candidate_oid: transfer.candidate_oid,
      file_manifest_sha256: transfer.file_manifest_sha256,
      target_instance_id: transfer.target_instance_id,
    });
    setBusy(false);
    if (result.ok) {
      setStatus(`Consented transfer ${transfer.candidate_oid.slice(0, 8)} → target instance.`);
      props.onConsented?.();
    } else {
      const code = result.error.kind === "http" ? `HTTP ${String(result.error.status)}` : result.error.kind;
      setStatus(`Transfer consent rejected (${code}).`);
    }
  };

  return (
    <Dialog controller={controller} open={open()} onOpenChange={setOpen}>
      <DialogTrigger class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary">
        Relay
      </DialogTrigger>
      <DialogSurface
        title="In-place human relay & worktree transfer"
        description="Hand off driver control in-place with zero Git movement, or consent to a scanned candidate_oid snapshot transfer."
      >
        <div class="flex flex-col gap-lg">
          <section class="flex flex-col gap-sm rounded bg-surface p-md milled-bevel">
            <div class="flex items-baseline justify-between gap-sm">
              <h3 class="text-label-sm font-semibold text-on-surface">1. In-Place Web Relay (0 ms Git movement)</h3>
              <span class="font-mono text-mono-xs text-ink-secondary">{props.hostHostname ?? "host worktree"}</span>
            </div>
            <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
              Invite or hand off to @teammate
              <input
                type="text"
                list="relay-teammates"
                value={selectedTeammate()}
                placeholder="@Bob"
                class="min-h-9 rounded-sm border border-hairline bg-canvas px-sm text-body-sm text-on-surface"
                onInput={(e) => setSelectedTeammate(e.currentTarget.value)}
              />
              <datalist id="relay-teammates">
                <For each={props.teammates}>{(member) => <option value={member.display_name} />}</For>
              </datalist>
            </label>
            <label class="flex flex-col gap-xs text-label-sm text-ink-secondary">
              Handoff context
              <textarea
                rows="2"
                value={handoffNote()}
                placeholder="Keep dirty edits and finish worktree lock tests…"
                class="rounded-sm border border-hairline bg-canvas p-sm text-body-sm text-on-surface"
                onInput={(e) => setHandoffNote(e.currentTarget.value)}
              />
            </label>
            <div class="flex justify-end">
              <button
                type="button"
                class="inline-flex min-h-9 items-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen"
                onClick={sendInPlaceHandoff}
              >
                Hand off / Invite in-place
              </button>
            </div>
          </section>

          <section class="flex flex-col gap-sm rounded bg-code-well p-md milled-bevel">
            <h3 class="text-label-sm font-semibold text-on-surface">2. Pull to My Instance (Candidate-Bound Snapshot)</h3>
            <Show
              when={props.transfers.length > 0}
              fallback={
                <p class="text-body-sm text-ink-secondary">
                  No staged snapshot candidate yet. Run daemon staging on the host workstation to inspect a scrubbed <code class="font-mono text-mono-xs">candidate_oid</code> preview here.
                </p>
              }
            >
              <For each={props.transfers}>
                {(transfer) => (
                  <div class="flex flex-col gap-xs rounded-sm border border-hairline bg-surface p-sm">
                    <div class="flex items-baseline justify-between gap-sm font-mono text-mono-xs tabular-nums">
                      <span class="text-primary">OID {transfer.candidate_oid.slice(0, 12)}</span>
                      <span class="text-ink-secondary">state: {transfer.state}</span>
                    </div>
                    <p class="truncate font-mono text-mono-xs text-ink-secondary">manifest sha256: {transfer.file_manifest_sha256.slice(0, 20)}…</p>
                    <Show when={transfer.excluded_paths.length > 0}>
                      <p class="font-mono text-mono-xs text-amber-ink">Excluded ({String(transfer.excluded_paths.length)}): {transfer.excluded_paths.slice(0, 4).join(", ")}</p>
                    </Show>
                    <div class="flex items-center justify-between pt-xs">
                      <span class="font-mono text-mono-xs tabular-nums text-ink-secondary">
                        Target: {transfer.target_instance_id.slice(0, 8)}
                      </span>
                      <button
                        type="button"
                        disabled={!props.isDriver || busy() || transfer.state !== "staged"}
                        class="inline-flex min-h-9 items-center rounded-sm bg-surface-float px-sm text-label-sm text-on-surface milled-bevel hover:text-primary disabled:opacity-50"
                        onClick={() => void approveTransfer(transfer)}
                      >
                        {transfer.state === "consented" ? "Consented" : "Consent & Pull"}
                      </button>
                    </div>
                  </div>
                )}
              </For>
            </Show>
          </section>

          <Show when={status()}>{(msg) => <p role="status" class="text-label-sm text-on-surface">{msg()}</p>}</Show>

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
