import type { LatestSwitchProjection, RoomEvent } from "./wire-schemas.ts";

export type StageEvidence = "yes" | "no" | "pending";
export type SwitchReceiptPayload = Extract<RoomEvent, { kind: "switch_receipt" }>["payload"];

type FidelityReceiptSource = Pick<LatestSwitchProjection, "switch_id" | "from_run_id" | "to_agent_profile" | "fidelity"> &
  Pick<SwitchReceiptPayload, "observed_native_session_id">;

export interface FidelityReceiptView {
  readonly switchId: string;
  readonly fromRunId: string | null;
  readonly toProfile: string | null;
  readonly converted: StageEvidence;
  readonly installed: StageEvidence;
  readonly loaded: StageEvidence;
  readonly resumed: StageEvidence;
  readonly seededTargetSessionId: string | null;
  readonly observedNativeSessionId: string | null;
  readonly losses: readonly string[];
}

/** Viewport-independent switch progress state derived from the room projection's `latest_switch`. */
export interface SwitchProgressEntry {
  readonly switchId: string;
  readonly status: "initiated" | "completed" | "resumed" | "aborted";
  readonly receipt?: FidelityReceiptView | null | undefined;
  readonly error?: string | null | undefined;
  readonly seq?: number | null | undefined;
}

function toStage(value: boolean | null | undefined): StageEvidence {
  if (value === true) return "yes";
  if (value === false) return "no";
  return "pending";
}

export function extractFidelityReceipt(payload: FidelityReceiptSource): FidelityReceiptView {
  const fidelity = payload.fidelity;
  const losses: string[] = [];
  if (fidelity != null) {
    for (const [key, count] of Object.entries(fidelity.losses)) {
      if (count > 0) losses.push(`${key}: ${String(count)}`);
    }
  }

  return {
    switchId: payload.switch_id,
    fromRunId: payload.from_run_id ?? null,
    toProfile: payload.to_agent_profile || null,
    converted: toStage(fidelity?.converted),
    installed: toStage(fidelity?.installed),
    loaded: toStage(fidelity?.loaded),
    resumed: toStage(fidelity?.resumed),
    seededTargetSessionId: fidelity?.seeded_target_session_id ?? null,
    observedNativeSessionId: payload.observed_native_session_id ?? fidelity?.observed_native_session_id ?? null,
    losses,
  };
}

/** Converts a durable `latest_switch` projection from Control into a `SwitchProgressEntry`. */
export function switchProgressFromProjection(latest: LatestSwitchProjection): SwitchProgressEntry {
  if (latest.state === "aborted" || latest.state === "superseded") {
    return { switchId: latest.switch_id, status: "aborted", error: latest.error ?? null };
  }
  if (latest.state === "completed") {
    const receipt = extractFidelityReceipt(latest);
    return {
      switchId: latest.switch_id,
      status: receipt.resumed === "yes" ? "resumed" : "completed",
      receipt,
    };
  }
  return { switchId: latest.switch_id, status: "initiated" };
}

