import { describe, expect, it } from "vitest";
import type { LatestSwitchProjection } from "./contract.ts";
import { extractFidelityReceipt, switchProgressFromProjection } from "./switch-receipt.ts";
import { AT, RUN_ID, uuid } from "../test-support/wire.ts";

type Fidelity = NonNullable<LatestSwitchProjection["fidelity"]>;

const noLosses: Fidelity["losses"] = {
  encrypted_thinking_stripped: 0,
  role_flattened: 0,
  aborted_partial_tool: 0,
  truncated_tool_output: 0,
  fallback_constructed_context: 0,
};
const fidelity = (overrides: Partial<Fidelity> = {}): Fidelity => ({
  converted: true,
  installed: true,
  loaded: true,
  resumed: true,
  seeded_target_session_id: null,
  losses: noLosses,
  ...overrides,
});
const latest = (overrides: Partial<LatestSwitchProjection> = {}): LatestSwitchProjection => ({
  switch_id: uuid(900),
  from_run_id: RUN_ID,
  to_agent_profile: "omp",
  state: "completed",
  fidelity: fidelity(),
  error: null,
  updated_at: AT,
  ...overrides,
});

describe("fidelity receipt", () => {
  it("reports each stage as yes, no or pending", () => {
    const receipt = extractFidelityReceipt(latest({ fidelity: fidelity({ installed: false, resumed: null }) }));
    expect(receipt).toMatchObject({ converted: "yes", installed: "no", loaded: "yes", resumed: "pending" });
    expect(extractFidelityReceipt(latest({ fidelity: null }))).toMatchObject({ converted: "pending", losses: [] });
  });

  it("lists only the non-zero losses", () => {
    const losses = { ...noLosses, role_flattened: 2, truncated_tool_output: 1 };
    expect(extractFidelityReceipt(latest({ fidelity: fidelity({ losses }) })).losses).toEqual(["role_flattened: 2", "truncated_tool_output: 1"]);
  });

  it.each([
    ["the payload", "from-payload", "from-fidelity", "from-payload"],
    ["the fidelity block", undefined, "from-fidelity", "from-fidelity"],
    ["neither", undefined, undefined, null],
  ])("takes the observed native session id from %s", (_source, onPayload, onFidelity, expected) => {
    const receipt = extractFidelityReceipt({
      ...latest({ fidelity: fidelity(onFidelity === undefined ? {} : { observed_native_session_id: onFidelity }) }),
      ...(onPayload === undefined ? {} : { observed_native_session_id: onPayload }),
    });
    expect(receipt.observedNativeSessionId).toBe(expected);
  });
});

describe("switch progress from latest_switch", () => {
  it.each([
    ["pending", true, "initiated", false],
    ["stop_proven", true, "initiated", false],
    ["completed", null, "completed", true],
    ["completed", true, "resumed", true],
    ["aborted", true, "aborted", false],
    ["superseded", true, "aborted", false],
  ] as const)("state %s (resumed: %s) is %s", (state, resumed, status, hasReceipt) => {
    const progress = switchProgressFromProjection(latest({ state, fidelity: fidelity({ resumed }) }));
    expect(progress.status).toBe(status);
    expect(progress.receipt != null).toBe(hasReceipt);
  });
});
