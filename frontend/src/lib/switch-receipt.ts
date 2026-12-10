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
