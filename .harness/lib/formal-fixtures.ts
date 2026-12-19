import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { auditMutantSource, auditProductionNonVacuity, loadFormalConfig } from "./formal-config.ts";
import type { FixtureCase, FixtureConfig, FormalConfig, MutantConfig } from "./formal-config.ts";
import type { HarnessContext } from "./types.ts";
import {
  FormalError,
  auditTraceText,
  checkMutant,
  compareTraceText,
  runQuintTests,
  runTlcSafety,
  runWitnessCandidate,
} from "./formal.ts";

export interface FixtureOutcome {
  accepted: boolean;
  reason: string;
  detail: string;
}

export async function runFixtureCase(
  context: HarnessContext,
  root: string,
  fixtureConfig: FixtureConfig,
  fixtureCase: FixtureCase,
  apalacheVersion: string,
): Promise<FixtureOutcome> {
  const specRel = fixtureCase.spec ? path.posix.join(fixtureConfig.specsDir, fixtureCase.spec) : "";
  if (fixtureCase.kind === "safety") {
    const result = await runTlcSafety(
      context,
      root,
      specRel,
      apalacheVersion,
      fixtureCase.invariant
        ? {
            expectedInvariants: [fixtureCase.invariant],
            timeoutMs: 120000,
            memoryLimitMb: 512,
            requireQuintVerify: fixtureCase.requireQuintVerify === true,
          }
        : {
            timeoutMs: 120000,
            memoryLimitMb: 512,
            requireQuintVerify: fixtureCase.requireQuintVerify === true,
          },
    );
    if (result.ok) return { accepted: true, reason: "accepted", detail: "" };
    if (result.reason === "invariant_violation" && fixtureCase.invariant && result.violatedInvariant !== fixtureCase.invariant) {
      return { accepted: false, reason: "wrong_invariant_violated", detail: result.detail };
    }
    return { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "tests") {
    const result = await runQuintTests(context, root, specRel);
    return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "mutant") {
    const mutant: MutantConfig = {
      id: fixtureCase.id,
      invariant: fixtureCase.invariant ?? "",
      anchor: fixtureCase.anchor ?? "",
      find: fixtureCase.find ?? "",
      replace: fixtureCase.replace ?? "",
      limits: fixtureCase.limits ?? { timeLimitSeconds: 30, memoryLimitMb: 512 },
      fallback: { seed: 1, maxSteps: 10 },
    };
    const result = await checkMutant(context, root, specRel, mutant, apalacheVersion);
    return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "invariant-anchor") {
    const source = readFileSync(path.join(root, specRel), "utf8");
    const findings = auditMutantSource(source, fixtureCase.invariants ?? [], [
      {
        id: fixtureCase.id,
        invariant: fixtureCase.invariant ?? fixtureCase.invariants?.[0] ?? "",
        anchor: fixtureCase.anchor ?? "// mutant:missing-anchor",
        find: fixtureCase.find ?? "",
      },
    ]);
    if (findings.length === 0) return { accepted: true, reason: "accepted", detail: "" };
    const first = findings[0];
    return { accepted: false, reason: first?.reason ?? "mutant_anchor_missing", detail: first?.detail ?? "" };
  }
  if (fixtureCase.kind === "witness" && fixtureCase.witness) {
    const result = await runWitnessCandidate(context, root, specRel, fixtureCase.witness);
    return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "trace-drift" && fixtureCase.witness && fixtureCase.trace) {
    const candidate = await runWitnessCandidate(context, root, specRel, fixtureCase.witness);
    if (!candidate.ok) return { accepted: false, reason: candidate.reason, detail: candidate.detail };
    const traceFile = path.join(root, fixtureCase.trace);
    if (!existsSync(traceFile)) return { accepted: false, reason: "trace_missing", detail: fixtureCase.trace };
    const checkedIn = readFileSync(traceFile, "utf8");
    const differences = compareTraceText(checkedIn, candidate.traceText);
    if (differences.length === 0) return { accepted: true, reason: "accepted", detail: "" };
    return { accepted: false, reason: differences[0] ?? "trace_drift", detail: fixtureCase.trace };
  }
  if (fixtureCase.kind === "host-path" && fixtureCase.trace) {
    const traceFile = path.join(root, fixtureCase.trace);
    if (!existsSync(traceFile)) return { accepted: false, reason: "trace_missing", detail: fixtureCase.trace };
    const reasons = auditTraceText(readFileSync(traceFile, "utf8"));
    if (reasons.length === 0) return { accepted: true, reason: "accepted", detail: "" };
    return { accepted: false, reason: reasons[0] ?? "host_path_unknown", detail: fixtureCase.trace };
  }
  if (fixtureCase.kind === "production-discovery") {
    const fixtureDir = path.join(root, fixtureConfig.specsDir, fixtureCase.spec ?? fixtureCase.id);
    let config: FormalConfig;
    try {
      config = loadFormalConfig(fixtureDir);
    } catch (error) {
      throw new FormalError(
        "fixture_config_error",
        `${fixtureDir}: ${error instanceof Error ? error.message : String(error)}`,
      );
    }
    const audit = auditProductionNonVacuity(fixtureDir, config);
    const detail = `${fixtureCase.spec ?? fixtureCase.id}: ${audit.detail}`;
    if (audit.ok) return { accepted: true, reason: "accepted", detail };
    return { accepted: false, reason: audit.reason, detail };
  }
  throw new FormalError("fixture_kind_unknown", fixtureCase.kind);
}
