import { cpSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { auditMutantSource, auditProductionNonVacuity, loadFormalConfig } from "./formal-config.ts";
import type { FixtureCase, FixtureConfig, FormalConfig, MutantConfig } from "./formal-config.ts";
import { matchesExpectedTlcViolation } from "./formal-tlc.ts";
import type { HarnessContext } from "./types.ts";
import {
  FormalError,
  auditTraceText,
  checkMutant,
  compareTraceText,
  runQuintTests,
  runTlcSafety,
  runWitnessCandidate,
  verifyExecutableClockSchedule,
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
    if (result.reason === "invariant_violation") {
      if (!fixtureCase.invariant) {
        return { accepted: false, reason: "fixture_missing_invariant", detail: `${fixtureCase.id}: invariant_violation fixture must name invariant` };
      }
      if (fixtureCase.expectedMessageCode === undefined) {
        return { accepted: false, reason: "fixture_missing_message_code", detail: `${fixtureCase.id}: invariant_violation fixture must name expectedMessageCode` };
      }
      if (result.violatedInvariant !== fixtureCase.invariant) {
        return { accepted: false, reason: "wrong_invariant_violated", detail: result.detail };
      }
      if (result.messageCode !== fixtureCase.expectedMessageCode) {
        return {
          accepted: false,
          reason: "wrong_message_code",
          detail: `${fixtureCase.id}: expected EC ${String(fixtureCase.expectedMessageCode)} got EC ${String(result.messageCode)}`,
        };
      }
      if (
        !result.verdict ||
        !matchesExpectedTlcViolation(result.verdict, {
          kind: "invariant_violation",
          name: fixtureCase.invariant,
          messageCode: fixtureCase.expectedMessageCode,
        })
      ) {
        return {
          accepted: false,
          reason: "missing_counterexample_trace",
          detail: `${fixtureCase.id}: invariant violation lacked validated EC 2217 counterexample trace`,
        };
      }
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
  if (fixtureCase.kind === "clock-schedule-mutation") {
    if (!fixtureCase.spec || !fixtureCase.find || fixtureCase.replace === undefined) {
      throw new FormalError("fixture_config_error", `${fixtureCase.id}: clock-schedule-mutation requires spec, find, and replace`);
    }
    const scratch = mkdtempSync(path.join(tmpdir(), "symmetry-formal-clock-fixture-"));
    try {
      const srcDir = path.dirname(path.join(root, fixtureCase.spec));
      const relDir = path.posix.dirname(fixtureCase.spec);
      cpSync(srcDir, path.join(scratch, relDir), { recursive: true });
      const targetPath = path.join(scratch, fixtureCase.spec);
      const original = readFileSync(targetPath, "utf8");
      const first = original.indexOf(fixtureCase.find);
      const last = original.lastIndexOf(fixtureCase.find);
      if (first < 0) {
        return { accepted: false, reason: "fixture_find_missing", detail: `${fixtureCase.id}: pattern not found in ${fixtureCase.spec}` };
      }
      if (first !== last) {
        return { accepted: false, reason: "fixture_find_not_unique", detail: `${fixtureCase.id}: pattern matches multiple places in ${fixtureCase.spec}` };
      }
      const mutated = `${original.slice(0, first)}${fixtureCase.replace}${original.slice(first + fixtureCase.find.length)}`;
      writeFileSync(targetPath, mutated);
      const result = await verifyExecutableClockSchedule(context, scratch, fixtureCase.spec, apalacheVersion, {
        checkAllTransitions: true,
      });
      return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  }
  throw new FormalError("fixture_kind_unknown", fixtureCase.kind);
}
