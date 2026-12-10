import type { LatestSwitchProjection, PendingApprovalProjection, RoomEvent } from "./wire-schemas.ts";

export type StageEvidence = "yes" | "no" | "pending";

export interface FidelityReceiptView {
  readonly switchId: string | null;
  readonly fromRunId: string | null;
  readonly fromProfile: string | null;
  readonly toProfile: string | null;
  readonly converted: StageEvidence;
  readonly installed: StageEvidence;
  readonly loaded: StageEvidence;
  readonly resumed: StageEvidence;
  readonly seededTargetSessionId: string | null;
  readonly observedNativeSessionId: string | null;
  readonly losses: readonly string[];
}

/** Viewport-independent switch progress state tracked by `switch_id` before window trimming (P1-05). */
export interface SwitchProgressEntry {
  readonly switchId: string;
  readonly status: "initiated" | "completed" | "resumed" | "aborted";
  readonly receipt?: FidelityReceiptView | null | undefined;
  readonly error?: string | null | undefined;
  readonly seq?: number | null | undefined;
}

export const SWITCH_PROGRESS_CAP = 16;

/** A switch whose durable outcome is known (completed, resumed or aborted). */
export const isSwitchResolved = (entry: SwitchProgressEntry | undefined): boolean => entry !== undefined && entry.status !== "initiated";

/**
 * Local `switch_agent` correlations (R4-P3-01): `unresolved` still await a durable outcome and are read
 * back after every join (P1-05); `protectedIds` adds the latest (displayed) local switch. Only these
 * survive the ring cap, so resolved local switches age out and long-lived tabs stay bounded.
 */
export function localSwitchIds(
  commands: Iterable<{ readonly kind: string; readonly switchId?: string | null | undefined }>,
  progress: ReadonlyMap<string, SwitchProgressEntry>,
): { readonly unresolved: readonly string[]; readonly protectedIds: ReadonlySet<string> } {
  const unresolved: string[] = [];
  let latest: string | null = null;
  for (const command of commands) {
    if (command.kind !== "switch_agent" || command.switchId == null) continue;
    latest = command.switchId;
    if (!isSwitchResolved(progress.get(command.switchId))) unresolved.push(command.switchId);
  }
  const protectedIds = new Set(unresolved);
  if (latest !== null) protectedIds.add(latest);
  return { unresolved, protectedIds };
}

function toStage(value: unknown): StageEvidence {
  if (value === true) return "yes";
  if (value === false) return "no";
  return "pending";
}

/**
 * Decodes Control's real nested `switch_receipt` payload (`to_agent_profile`,
 * nested `fidelity: { converted, installed, loaded, resumed, losses: string[] }`)
 * without inventing success from counts or losing `false` vs `pending/unknown`.
 */
export function extractFidelityReceipt(payload: Readonly<Record<string, unknown>>): FidelityReceiptView {
  const nested =
    typeof payload["fidelity"] === "object" && payload["fidelity"] !== null
      ? (payload["fidelity"] as Record<string, unknown>)
      : null;
  const source = nested ?? payload;
  const switchId = typeof payload["switch_id"] === "string" ? payload["switch_id"] : null;
  const fromRunId = typeof payload["from_run_id"] === "string" ? payload["from_run_id"] : null;
  const fromProfile = typeof payload["from_profile"] === "string" ? payload["from_profile"] : null;
  const toProfile =
    typeof payload["to_agent_profile"] === "string"
      ? payload["to_agent_profile"]
      : typeof payload["to_profile"] === "string"
        ? payload["to_profile"]
        : null;
  const seededTargetSessionId =
    typeof source["seeded_target_session_id"] === "string" ? source["seeded_target_session_id"] : null;
  const observedNativeSessionId =
    typeof payload["observed_native_session_id"] === "string"
      ? payload["observed_native_session_id"]
      : typeof source["observed_native_session_id"] === "string"
        ? source["observed_native_session_id"]
        : null;

  const lossesRaw = source["losses"];
  const losses: string[] = [];
  if (Array.isArray(lossesRaw)) {
    for (const item of lossesRaw) {
      if (typeof item === "string" && item.trim() !== "") losses.push(item);
    }
  } else if (typeof lossesRaw === "object" && lossesRaw !== null) {
    for (const [k, v] of Object.entries(lossesRaw as Record<string, unknown>)) {
      if (typeof v === "string" || typeof v === "number" || typeof v === "boolean") losses.push(`${k}: ${String(v)}`);
    }
  }

  return {
    switchId,
    fromRunId,
    fromProfile,
    toProfile,
    converted: toStage(source["converted"]),
    installed: toStage(source["installed"]),
    loaded: toStage(source["loaded"]),
    resumed: toStage(source["resumed"]),
    seededTargetSessionId,
    observedNativeSessionId,
    losses,
  };
}

const STATUS_RANK: Record<SwitchProgressEntry["status"], number> = {
  initiated: 0,
  completed: 1,
  resumed: 2,
  aborted: 2,
};

/** Converts a durable `latest_switch` projection from Control into a `SwitchProgressEntry`. */
export function switchProgressFromProjection(latest: LatestSwitchProjection): SwitchProgressEntry {
  if (latest.state === "aborted" || latest.state === "superseded") {
    return { switchId: latest.switch_id, status: "aborted", error: latest.error ?? null };
  }
  if (latest.state === "completed") {
    const receipt = extractFidelityReceipt({
      switch_id: latest.switch_id,
      from_run_id: latest.from_run_id ?? undefined,
      to_agent_profile: latest.to_agent_profile ?? undefined,
      ...(latest.fidelity ? { fidelity: latest.fidelity } : {}),
    });
    return {
      switchId: latest.switch_id,
      status: receipt.resumed === "pending" ? "completed" : "resumed",
      receipt,
    };
  }
  return { switchId: latest.switch_id, status: "initiated" };
}

/** Extracts a `SwitchProgressEntry` and optional `FidelityReceiptView` from a sequenced room event. */
export function switchProgressFromEvent(
  event: RoomEvent,
): { readonly entry: SwitchProgressEntry | null; readonly latestReceipt: FidelityReceiptView | null } {
  const switchId = typeof event.payload["switch_id"] === "string" ? event.payload["switch_id"] : null;
  if (event.kind === "switch_receipt") {
    const receipt = extractFidelityReceipt(event.payload);
    if (switchId === null) return { entry: null, latestReceipt: receipt };
    return {
      latestReceipt: receipt,
      entry: {
        switchId,
        status: receipt.resumed === "pending" ? "completed" : "resumed",
        receipt,
        seq: event.seq,
      },
    };
  }
  if (event.kind === "system_notice" && switchId !== null) {
    const notice = event.payload["notice"];
    if (notice === "agent_switch_aborted") {
      const errText = typeof event.payload["error"] === "string" ? event.payload["error"] : null;
      return {
        latestReceipt: null,
        entry: { switchId, status: "aborted", error: errText, seq: event.seq },
      };
    }
    if (notice === "agent_switch_initiated") {
      return {
        latestReceipt: null,
        entry: { switchId, status: "initiated", seq: event.seq },
      };
    }
  }
  return { entry: null, latestReceipt: null };
}

/**
 * Inserts or advances a `SwitchProgressEntry` inside a bounded immutable map (R4-P3-01),
 * returning the original map reference when nothing changed so subscribers avoid churn.
 * Protected switch IDs (unresolved or displayed local switches) are never evicted by the ring cap.
 */
export function upsertSwitchProgress(
  current: ReadonlyMap<string, SwitchProgressEntry>,
  next: SwitchProgressEntry,
  protectedIds: ReadonlySet<string>,
  cap = SWITCH_PROGRESS_CAP,
): ReadonlyMap<string, SwitchProgressEntry> {
  const existing = current.get(next.switchId);
  if (existing !== undefined) {
    if (existing.seq != null && next.seq != null && next.seq < existing.seq) return current;
    if (STATUS_RANK[next.status] < STATUS_RANK[existing.status]) return current;
    if (
      existing.status === next.status &&
      existing.error === next.error &&
      existing.seq === next.seq &&
      existing.receipt?.resumed === next.receipt?.resumed &&
      existing.receipt?.observedNativeSessionId === next.receipt?.observedNativeSessionId
    ) {
      return current;
    }
  }
  const updated = new Map(current);
  updated.delete(next.switchId);
  updated.set(next.switchId, next);
  if (updated.size > cap) {
    for (const key of updated.keys()) {
      if (updated.size <= cap) break;
      if (key !== next.switchId && !protectedIds.has(key)) updated.delete(key);
    }
  }
  return updated;
}

/** Applies one sequenced `approval_state` room event onto the current pending-approvals projection. */
export function applyApprovalStateEvent(
  current: readonly PendingApprovalProjection[],
  event: RoomEvent,
): readonly PendingApprovalProjection[] {
  const aid =
    typeof event.payload["approval_request_id"] === "string"
      ? event.payload["approval_request_id"]
      : typeof event.payload["approval_id"] === "string"
        ? event.payload["approval_id"]
        : null;
  const status = typeof event.payload["status"] === "string" ? event.payload["status"] : null;
  if (aid === null || status === null) return current;
  if (status !== "pending") {
    return current.filter((a) => a.approval_id !== aid);
  }
  const runId = typeof event.payload["run_id"] === "string" ? event.payload["run_id"] : "";
  const turnId = typeof event.payload["turn_id"] === "string" ? event.payload["turn_id"] : "";
  const existingIdx = current.findIndex((a) => a.approval_id === aid);
  const nextItem: PendingApprovalProjection = {
    approval_id: aid,
    run_id: runId,
    turn_id: turnId,
    status: "pending",
    payload: event.payload,
    requested_at: event.occurred_at,
  };
  if (existingIdx === -1) {
    return [...current, nextItem];
  }
  // Merge payload preview fields without dropping previously known tool preview keys.
  const prev = current[existingIdx];
  return [
    ...current.slice(0, existingIdx),
    { ...nextItem, payload: { ...prev?.payload, ...event.payload } },
    ...current.slice(existingIdx + 1),
  ];
}
