import type {
  ApprovalPayloadProjection,
  LatestSwitchProjection,
  PendingApprovalProjection,
  RoomEvent,
  SwitchFidelityProjection,
} from "./wire-schemas.ts";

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

/** Viewport-independent switch progress state derived from the room projection's `latest_switch`. */
export interface SwitchProgressEntry {
  readonly switchId: string;
  readonly status: "initiated" | "completed" | "resumed" | "aborted";
  readonly receipt?: FidelityReceiptView | null | undefined;
  readonly error?: string | null | undefined;
  readonly seq?: number | null | undefined;
}

function toStage(value: unknown): StageEvidence {
  if (value === true) return "yes";
  if (value === false) return "no";
  return "pending";
}

function asRecord(value: object): Record<string, unknown> {
  return value as Record<string, unknown>;
}

/**
 * Decodes the contract `SwitchFidelity` payload (`to_agent_profile`, nested `fidelity` with
 * boolean stages and numeric loss counters), preserving the distinction between false and
 * pending/unknown without inventing success from counts.
 */
export function extractFidelityReceipt(payload: object): FidelityReceiptView {
  const record = asRecord(payload);
  const nested = typeof record["fidelity"] === "object" && record["fidelity"] !== null ? asRecord(record["fidelity"]) : null;
  const source = nested ?? record;
  const switchId = typeof record["switch_id"] === "string" ? record["switch_id"] : null;
  const fromRunId = typeof record["from_run_id"] === "string" ? record["from_run_id"] : null;
  const fromProfile = typeof record["from_profile"] === "string" ? record["from_profile"] : null;
  const toProfile =
    typeof record["to_agent_profile"] === "string"
      ? record["to_agent_profile"]
      : typeof record["to_profile"] === "string"
        ? record["to_profile"]
        : null;
  const seededTargetSessionId = typeof source["seeded_target_session_id"] === "string" ? source["seeded_target_session_id"] : null;
  const observedNativeSessionId =
    typeof record["observed_native_session_id"] === "string"
      ? record["observed_native_session_id"]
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
    for (const [key, value] of Object.entries(asRecord(lossesRaw))) {
      if (typeof value === "number" && value > 0) losses.push(`${key}: ${String(value)}`);
      else if (typeof value === "string" && value.trim() !== "") losses.push(value);
      else if (value === true) losses.push(key);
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

/** Converts a durable `latest_switch` projection from Control into a `SwitchProgressEntry`. */
export function switchProgressFromProjection(latest: LatestSwitchProjection): SwitchProgressEntry {
  if (latest.state === "aborted" || latest.state === "superseded") {
    return { switchId: latest.switch_id, status: "aborted", error: latest.error ?? null };
  }
  if (latest.state === "completed") {
    const fidelity: SwitchFidelityProjection | null = latest.fidelity ?? null;
    const receipt = extractFidelityReceipt({
      switch_id: latest.switch_id,
      ...(latest.from_run_id ? { from_run_id: latest.from_run_id } : {}),
      ...(latest.to_agent_profile ? { to_agent_profile: latest.to_agent_profile } : {}),
      ...(fidelity ? { fidelity } : {}),
    });
    return {
      switchId: latest.switch_id,
      status: receipt.resumed === "yes" ? "resumed" : "completed",
      receipt,
    };
  }
  return { switchId: latest.switch_id, status: "initiated" };
}

/** Applies one sequenced `approval_state` room event onto the current pending-approvals projection. */
export function applyApprovalStateEvent(
  current: readonly PendingApprovalProjection[],
  event: RoomEvent,
): readonly PendingApprovalProjection[] {
  if (event.kind !== "approval_state") return current;
  const payload = event.payload;
  if (payload.status !== "pending") {
    return current.filter((a) => a.approval_id !== payload.approval_request_id);
  }
  const nextPayload: ApprovalPayloadProjection = {
    ...(payload.tool_name !== undefined ? { tool_name: payload.tool_name } : {}),
    ...(payload.tool !== undefined ? { tool: payload.tool } : {}),
    ...(payload.command !== undefined ? { command: payload.command } : {}),
    ...(payload.summary !== undefined ? { summary: payload.summary } : {}),
  };
  const index = current.findIndex((a) => a.approval_id === payload.approval_request_id);
  const previous = index === -1 ? undefined : current[index];
  const nextItem: PendingApprovalProjection = {
    approval_id: payload.approval_request_id,
    run_id: payload.run_id,
    turn_id: payload.turn_id,
    status: "pending",
    payload: { ...previous?.payload, ...nextPayload },
    requested_at: event.occurred_at,
  };
  if (index === -1) return [...current, nextItem];
  return [...current.slice(0, index), nextItem, ...current.slice(index + 1)];
}
