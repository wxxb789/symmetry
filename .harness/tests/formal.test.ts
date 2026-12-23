import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import formalChecks from "../checks/formal.ts";
import {
  auditBounds,
  auditMutantLimits,
  auditMutantSource,
  auditProductionGate,
  auditProductionNonVacuity,
  loadFixtureConfig,
  loadFormalConfig,
} from "../lib/formal-config.ts";
import {
  auditTraceText,
  classifyTlcResult,
  parseTlcSeconds,
  quintRunNamesViolation,
  runTlcSafety,
} from "../lib/formal.ts";
import { mapClockEdgePropertyVerdict, mapClockReachVerdict } from "../lib/formal-tlc.ts";
import { runFixtureCase } from "../lib/formal-fixtures.ts";
import { canonicalizeItf, detectHostPathReasons, hasVolatileMetadata } from "../lib/formal-trace.ts";
import { TimeoutError, makeContext } from "../lib/process.ts";
import type { HarnessContext, ProcessResult, RunOptions } from "../lib/types.ts";
import { executeChecks } from "../lib/report.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

test("must-fail: formal checks fail closed when Quint and java are unavailable", async () => {
  const context = makeContext(ROOT, { env: { PATH: "" } });
  const verdict = await executeChecks(formalChecks, context);
  assert.equal(verdict.ok, false);
  assert.ok(verdict.results.length > 0);
  for (const result of verdict.results) {
    assert.notEqual(result.status, "PASS", `${result.id} passed without the toolchain`);
    assert.notEqual(result.status, "SKIP", `${result.id} skipped without the toolchain`);
    assert.equal(result.status, "FAIL", `${result.id} did not fail closed`);
  }
  const toolchain = verdict.results.find((result) => result.id === "formal.toolchain");
  assert.match(toolchain?.detail ?? "", /missing_toolchain|toolchain_failure/);
});

test("canonical ITF normalization strips volatile metadata and host-specific source paths", () => {
  const raw = JSON.stringify({
    "#meta": {
      format: "ITF",
      "format-description": "https://apalache-mc.org/docs/adr/015adr-trace.html",
      source: path.join(ROOT, "specs/quint/run_fence_witnesses.qnt"),
      description: "Created by Quint",
      timestamp: 1797642596535,
      status: "observed",
    },
    vars: ["lastCode"],
    states: [{ "#meta": { index: 0 }, lastCode: "init" }],
  });
  const canonical = canonicalizeItf(raw, ROOT, "specs/quint/run_fence_witnesses.qnt");
  assert.equal((canonical.document["#meta"] as Record<string, unknown>).source, "specs/quint/run_fence_witnesses.qnt");
  assert.equal(hasVolatileMetadata(canonical.text), false);
  assert.deepEqual(detectHostPathReasons(canonical.text), []);
  const fromOtherRoot = canonicalizeItf(raw, path.join(ROOT, "nested"), "specs/quint/run_fence_witnesses.qnt");
  assert.equal(fromOtherRoot.text, canonical.text);
});

test("host-path detection covers absolute paths, drive letters, backslashes, and file: URIs", () => {
  const fixtures = loadFixtureConfig(ROOT);
  const expected: Record<string, string> = {
    "host-absolute.itf.json": "host_path_absolute",
    "host-drive-letter.itf.json": "host_path_drive_letter",
    "host-backslash.itf.json": "host_path_backslash",
    "host-file-uri.itf.json": "host_path_file_uri",
  };
  for (const [file, reason] of Object.entries(expected)) {
    const text = readFileSync(path.join(ROOT, "specs/quint-must-fail/traces", file), "utf8");
    assert.ok((detectHostPathReasons(text) as string[]).includes(reason), `${file} should report ${reason}`);
    assert.ok(auditTraceText(text).includes(reason));
  }
  assert.ok(fixtures.cases.some((entry) => entry.kind === "host-path"));
  assert.deepEqual(detectHostPathReasons(JSON.stringify({ x: "a\nb" })), []);
  assert.deepEqual(detectHostPathReasons(JSON.stringify({ x: "a\\b" })), ["host_path_backslash"]);
  const withVolatile = JSON.stringify({ "#meta": { source: "specs/quint/traces/x.itf.json", timestamp: 1 }, vars: [], states: [] });
  assert.deepEqual(auditTraceText(withVolatile), ["volatile_metadata"]);
});

test("production discovery and anchor audit report the required failure reasons", () => {
  assert.deepEqual(
    auditProductionGate({ specFiles: [], invariantNames: ["InvFenceMatch"], witnessCount: 1 }),
    ["no_production_spec"],
  );
  assert.deepEqual(
    auditProductionGate({ specFiles: ["specs/quint/run_fence.qnt"], invariantNames: [], witnessCount: 1 }),
    ["no_production_invariant"],
  );
  assert.deepEqual(
    auditProductionGate({ specFiles: ["specs/quint/run_fence.qnt"], invariantNames: ["InvFenceMatch"], witnessCount: 0 }),
    ["no_production_witness"],
  );
  const anchorless = readFileSync(path.join(ROOT, "specs/quint-must-fail/anchorless_invariant.qnt"), "utf8");
  assert.ok(
    auditMutantSource(anchorless, ["Safety"], [
      { id: "missing-anchor", invariant: "Safety", anchor: "// mutant:absent-anchor", find: "x == 0" },
    ]).some((finding) => finding.reason === "mutant_anchor_missing"),
  );
  const duplicateFind = `module duplicate_find {
  invariant Safety = x == 0

  // mutant:duplicate
  pure def allows(x: int): bool = x < 2

  pure def other(x: int): bool = x < 2
}
`;
  assert.ok(
    auditMutantSource(duplicateFind, ["Safety"], [
      { id: "duplicate", invariant: "Safety", anchor: "// mutant:duplicate", find: "x < 2" },
    ]).some((finding) => finding.reason === "mutant_find_not_unique"),
  );
  const misplacedAnchor = `module misplaced_anchor {
  invariant Safety = x == 0

  // mutant:misplaced
  pure def other(x: int): bool = true

  pure def guarded(x: int): bool = x < 2
}
`;
  assert.ok(
    auditMutantSource(misplacedAnchor, ["Safety"], [
      { id: "misplaced", invariant: "Safety", anchor: "// mutant:misplaced", find: "x < 2" },
    ]).some((finding) => finding.reason === "mutant_anchor_misplaced"),
  );
  const config = loadFormalConfig(ROOT);
  const [fence, authority] = config.configurations;
  assert.ok(fence && authority);
  assert.equal(fence.invariants.length, 10);
  assert.equal(fence.witnesses.length, 11);
  assert.equal(fence.mutants.length, 13);
  assert.equal(authority.invariants.length, 21);
  assert.equal(authority.witnesses.length, 9);
  assert.equal(authority.mutants.length, 32);
  const withoutAuthorityWitnesses = {
    ...config,
    configurations: [fence, { ...authority, witnesses: [] }],
  };
  const perConfigWitnessAudit = auditProductionNonVacuity(ROOT, withoutAuthorityWitnesses);
  assert.equal(perConfigWitnessAudit.ok, false);
  assert.equal(perConfigWitnessAudit.reason, "no_production_witness");
  assert.equal(perConfigWitnessAudit.detail, authority.id);
  assert.ok(
    auditMutantSource(
      `module unreferenced_anchor {
  invariant Safety = x == 0

  // mutant:stale
  // mutant:active
  pure def guarded(x: int): bool = x < 2
}
`,
      ["Safety"],
      [{ id: "active", invariant: "Safety", anchor: "// mutant:active", find: "x < 2" }],
    ).some((finding) => finding.reason === "mutant_anchor_unreferenced"),
  );
  assert.equal(
    auditMutantSource(
      `module unreferenced_anchor {
  invariant Safety = x == 0

  // mutant:stale
  // mutant:active
  pure def guarded(x: int): bool = x < 2
}
`,
      ["Safety"],
      [{ id: "active", invariant: "Safety", anchor: "// mutant:active", find: "x < 2" }],
      { checkUnreferencedAnchors: false },
    ).length,
    0,
  );
});

test("production-discovery and missing-anchor fixtures load actual fixture directories", async () => {
  const fixtures = loadFixtureConfig(ROOT);
  const context = makeContext(ROOT);
  const expected: Array<[string, string]> = [
    ["no-production-spec", "no_production_spec"],
    ["no-production-invariant", "no_production_invariant"],
    ["no-production-witness", "no_production_witness"],
    ["safety-invariant-without-anchor", "mutant_anchor_missing"],
  ];
  for (const [id, reason] of expected) {
    const fixtureCase = fixtures.cases.find((entry) => entry.id === id);
    assert.ok(fixtureCase, `missing fixture case ${id}`);
    const outcome = await runFixtureCase(context, ROOT, fixtures, fixtureCase, "0.62.4");
    assert.equal(outcome.accepted, false, `${id} was accepted`);
    assert.equal(outcome.reason, reason, `${id} rejected for ${outcome.reason}`);
  }
});

test("TLC duration parsing handles seconds, minutes, and hours", () => {
  assert.equal(parseTlcSeconds("Finished in 3s at (2026-12-19)"), 3);
  assert.equal(parseTlcSeconds("Finished in 01min 12s at (2026-12-19)"), 72);
  assert.equal(parseTlcSeconds("Finished in 1h 02min 03s at (2026-12-19)"), 3723);
  assert.equal(parseTlcSeconds("no duration here"), 0);
});

test("quint run fallback requires a real [violation] naming the target invariant", () => {
  const real = [
    "[violation] Found an issue (13ms at 77 traces/second).",
    "  ❌ Safety",
    "Use --seed=0x1 --backend=typescript to reproduce.",
    "error: Invariant violated",
  ].join("\n");
  assert.equal(quintRunNamesViolation(real, "Safety"), true);
  assert.equal(quintRunNamesViolation(real, "Other"), false);
  assert.equal(quintRunNamesViolation("Safety", "Safety"), false);
  assert.equal(quintRunNamesViolation("[violation]\n  ❌ Other\nSafety", "Safety"), false);
  assert.equal(quintRunNamesViolation("[violation] Invariant Safety violated", "Safety"), true);
});

test("mutant limit audit rejects limits below the unmutated TLC baseline", () => {
  assert.deepEqual(
    auditMutantLimits([{ id: "mutant", limits: { timeLimitSeconds: 9, memoryLimitMb: 512 } }], 9000),
    [],
  );
  const below = auditMutantLimits(
    [{ id: "mutant", limits: { timeLimitSeconds: 8, memoryLimitMb: 512 } }],
    9000,
  );
  assert.equal(below.length, 1);
  assert.equal(below[0]?.reason, "mutant_limit_below_baseline");
  assert.match(below[0]?.detail ?? "", /mutant limit=8s baseline=9s/);
});

test("composed bounds and ReadonlyRuns>=2 fail closed without invoking Quint", () => {
  const config = loadFormalConfig(ROOT);
  const [fence, authority] = config.configurations;
  assert.ok(fence && authority);
  const fenceSpec = readFileSync(path.join(ROOT, "specs/quint", fence.safetySpec), "utf8");
  const authoritySpec = readFileSync(path.join(ROOT, "specs/quint", authority.safetySpec), "utf8");
  assert.deepEqual(auditBounds(fenceSpec, fence.bounds), []);
  assert.deepEqual(auditBounds(authoritySpec, authority.bounds), []);

  // Omitting optional Worktrees must NOT bypass composed-domain boundary validation.
  const weakenedWriters = authoritySpec.replace('Set("r1", "r2")', 'Set("r1")');
  const { Worktrees: _omittedWorktrees, ...boundsWithoutWorktrees } = authority.bounds;
  const partialProblems = auditBounds(weakenedWriters, boundsWithoutWorktrees);
  assert.ok(partialProblems.includes("bound_missing:Worktrees"), `expected bound_missing:Worktrees, got ${partialProblems.join(",")}`);
  assert.ok(partialProblems.includes("bound_too_small:WriterRuns"), `expected bound_too_small:WriterRuns, got ${partialProblems.join(",")}`);

  // Omitting all composed bounds on a composed spec must still fail closed.
  const {
    Worktrees: _w,
    WriterRuns: _wr,
    ReadonlyRuns: _rr,
    SwitchIds: _sw,
    ...baseBoundsOnly
  } = authority.bounds;
  const omittedAllProblems = auditBounds(weakenedWriters, baseBoundsOnly);
  for (const key of ["Worktrees", "WriterRuns", "ReadonlyRuns", "SwitchIds"]) {
    assert.ok(omittedAllProblems.includes(`bound_missing:${key}`), `expected bound_missing:${key}, got ${omittedAllProblems.join(",")}`);
  }
  assert.ok(omittedAllProblems.includes("bound_too_small:WriterRuns"));

  // Reducing ReadonlyRuns to a single reader ("r3") must fail both bounds audit and the contention witness.
  const oneReaderSpec = authoritySpec.replace('Set("r3", "r5")', 'Set("r3")');
  const oneReaderBounds = { ...authority.bounds, ReadonlyRuns: 1 };
  const oneReaderProblems = auditBounds(oneReaderSpec, oneReaderBounds);
  assert.ok(oneReaderProblems.includes("bound_too_small:ReadonlyRuns"), `expected bound_too_small:ReadonlyRuns, got ${oneReaderProblems.join(",")}`);
  assert.ok(oneReaderProblems.includes("bound_invalid:ReadonlyRuns"), `expected bound_invalid:ReadonlyRuns, got ${oneReaderProblems.join(",")}`);

  // Out-of-range ClockTicks (> MaxClock) must be rejected.
  const outOfRangeClockTicks = authoritySpec.replace(
    "Set(10, 11, 18, 19, 21, 22, 29, 30)",
    "Set(10, 11, 18, 19, 21, 22, 29, 30, 35)",
  );
  assert.ok(auditBounds(outOfRangeClockTicks, authority.bounds).includes("bound_invalid:ClockTicks_out_of_range"));

  // Evaluator-backed clock-schedule and one-reader negative fixtures are wired in the formal group only.
  const fixtures = loadFixtureConfig(ROOT);
  const fixtureIds = new Set(fixtures.cases.map((entry) => entry.id));
  for (const required of [
    "clock-schedule-missing-tick",
    "clock-schedule-disconnected-step",
    "clock-schedule-commented-jump",
    "clock-schedule-jump-after-non-clock-step",
    "clock-schedule-nonzero-init-29",
    "clock-schedule-nonzero-init-30",
    "witness-one-reader-domain",
  ]) {
    assert.ok(fixtureIds.has(required), `expected formal must-fail fixture ${required}`);
  }
});

function toolMsg(code: number, kind: number, body: string): string {
  return `@!@!@STARTMSG ${String(code)}:${String(kind)} @!@!@\n${body}\n@!@!@ENDMSG ${String(code)} @!@!@`;
}

test("TLC verdict classifier and clock mappers enforce fail-closed outcome matrix", () => {
  const okOut = [
    toolMsg(2193, 0, "Model checking completed. No error has been found."),
    toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
    toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
    toolMsg(2186, 0, "Finished in 2s at (2026-12-23)"),
  ].join("\n");
  assert.equal(classifyTlcResult({ code: 0, stdout: okOut, stderr: "" }).kind, "ok");

  // Success text paired with non-zero exit MUST fail closed (never "ok" or "clock_schedule_mismatch").
  const badExitWithOkText = classifyTlcResult({ code: 1, stdout: okOut, stderr: "" });
  assert.equal(badExitWithOkText.kind, "tlc_error");
  assert.equal(mapClockEdgePropertyVerdict(badExitWithOkText, "spec.qnt").reason, "tlc_error");
  assert.equal(mapClockReachVerdict(badExitWithOkText, "spec.qnt", [10, 30]).reason, "tlc_error");

  // Exit 0 without completion proof MUST fail closed as tlc_output_unparsed.
  const unparsedZero = classifyTlcResult({ code: 0, stdout: "TLC2 Version", stderr: "" });
  assert.equal(unparsedZero.kind, "tlc_output_unparsed");
  assert.equal(mapClockEdgePropertyVerdict(unparsedZero, "spec.qnt").reason, "tlc_output_unparsed");

  // Deadlock (exit 11 / EC 2114) MUST stay "deadlock", never "clock_schedule_mismatch".
  const deadlockOut = toolMsg(2114, 1, "Deadlock reached.");
  const deadlockVerdict = classifyTlcResult({ code: 11, stdout: deadlockOut, stderr: "" });
  assert.equal(deadlockVerdict.kind, "deadlock");
  assert.equal(mapClockEdgePropertyVerdict(deadlockVerdict, "spec.qnt").reason, "deadlock");
  assert.equal(mapClockReachVerdict(deadlockVerdict, "spec.qnt", [10, 30]).reason, "deadlock");

  // Syntax (exit 150 / EC 3002), runtime error (exit 75 / EC 1000), OOM MUST stay gate failures, never clock_schedule_mismatch.
  const syntaxVerdict = classifyTlcResult({ code: 150, stdout: toolMsg(3002, 1, "Parsing or semantic analysis failed."), stderr: "" });
  assert.equal(syntaxVerdict.kind, "tlc_error");
  assert.equal(mapClockEdgePropertyVerdict(syntaxVerdict, "spec.qnt").reason, "tlc_error");
  assert.equal(mapClockReachVerdict(syntaxVerdict, "spec.qnt", [10, 30]).reason, "tlc_error");

  const runtimeVerdict = classifyTlcResult({ code: 75, stdout: toolMsg(1000, 1, "TLC threw an unexpected exception."), stderr: "" });
  assert.equal(runtimeVerdict.kind, "tlc_error");
  assert.equal(mapClockEdgePropertyVerdict(runtimeVerdict, "spec.qnt").reason, "tlc_error");

  const oomVerdict = classifyTlcResult({ code: 1, stdout: "", stderr: "java.lang.OutOfMemoryError: Java heap space" });
  assert.equal(oomVerdict.kind, "oom");
  assert.equal(mapClockEdgePropertyVerdict(oomVerdict, "spec.qnt").reason, "tlc_oom");
  assert.equal(mapClockReachVerdict(oomVerdict, "spec.qnt", [10, 30]).reason, "tlc_oom");

  // Action property violation (exit 13 / EC 2112) on ClockEdgeProperty => clock_schedule_mismatch.
  const edgeFail = classifyTlcResult({ code: 13, stdout: toolMsg(2112, 1, "Action property ClockEdgeProperty is violated."), stderr: "" });
  assert.equal(edgeFail.kind, "property_violation");
  assert.equal(edgeFail.violatedProperty, "ClockEdgeProperty");
  assert.equal(mapClockEdgePropertyVerdict(edgeFail, "spec.qnt").reason, "clock_schedule_mismatch");

  // Initial state violation (exit 13 / EC 2108) on ClockStartsAtZero => clock_schedule_mismatch.
  const initFail = classifyTlcResult({ code: 13, stdout: toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:"), stderr: "" });
  assert.equal(initFail.kind, "property_violation");
  assert.equal(initFail.violatedProperty, "ClockStartsAtZero");
  assert.equal(initFail.violatedAtInit, true);
  assert.equal(mapClockReachVerdict(initFail, "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");
  assert.equal(mapClockEdgePropertyVerdict(initFail, "spec.qnt").reason, "clock_schedule_mismatch");

  // Reachability step 1: full traversal depth == ticks.length + 1 passes; initial-state violation or short depth rejects; clean ok rejects.
  const fullReachOut = [
    toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated."),
    toolMsg(2217, 4, "1: <Initial predicate>"),
    toolMsg(2217, 4, "2: <ClockEdgeStep>"),
    toolMsg(2217, 4, "3: <ClockEdgeStep>"),
  ].join("\n");
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 12, stdout: fullReachOut, stderr: "" }), "spec.qnt", [10, 30]).ok, true);

  const initMaxOut = toolMsg(2107, 1, "Invariant ClockScheduleNotReached is violated by the initial state:");
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 12, stdout: initMaxOut, stderr: "" }), "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 0, stdout: okOut, stderr: "" }), "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");
});

test("runTlcSafety enforces one shared monotonic deadline across quint verify and direct TLC", async () => {
  const fakeQuintHome = mkdtempSync(path.join(tmpdir(), "symmetry-quint-home-"));
  try {
  const fakeJarDir = path.join(fakeQuintHome, "apalache-dist-0.62.4", "apalache", "lib");
  mkdirSync(fakeJarDir, { recursive: true });
  writeFileSync(path.join(fakeJarDir, "apalache.jar"), "");
  const baseContext = makeContext(ROOT, { env: { QUINT_HOME: fakeQuintHome } });
  const verifyOk = [
    "No error has been found",
    "10 states generated, 5 distinct states found",
    "The depth of the complete state graph search is 2.",
  ].join("\n");
  const tlcOk = [
    toolMsg(2193, 0, "Model checking completed. No error has been found."),
    toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
    toolMsg(2194, 0, "The depth of the complete state graph search is 2."),
    toolMsg(2186, 0, "Finished in 1s at (2026-12-23)"),
  ].join("\n");
  const makeStubContext = (phaseDurationMs: { verify: number; compile: number; tlc: number }) => {
    let clockMs = 1000;
    const calls: Array<{ phase: string; timeoutMs: number }> = [];
    const context: HarnessContext = {
      ...baseContext,
      async run(command: string, args: readonly string[], options?: RunOptions): Promise<ProcessResult> {
        const timeoutMs = options?.timeoutMs ?? 0;
        const phase = args.includes("verify") ? "verify" : args.includes("compile") ? "compile" : "tlc";
        calls.push({ phase, timeoutMs });
        const delay = phaseDurationMs[phase];
        const mkResult = (code: number | null, stdout: string, timedOut = false, durationMs = delay): ProcessResult => ({
          command,
          args: [...args],
          code,
          signal: null,
          stdout,
          stderr: "",
          timedOut,
          durationMs,
        });
        if (timeoutMs > 0 && delay > timeoutMs) {
          clockMs += timeoutMs;
          throw new TimeoutError(mkResult(null, "", true, timeoutMs), timeoutMs);
        }
        clockMs += delay;
        if (phase === "verify") return mkResult(0, verifyOk);
        if (phase === "compile") return mkResult(0, "---- MODULE stub ----\nVARIABLE clock\n====\n");
        return mkResult(0, tlcOk);
      },
    };
    return { context, calls, nowMs: () => clockMs };
  };

  // Combined overrun: each phase (550s, 550s) individually fits inside 900s, but combined exceeds 900s => fail closed.
  const overrun = makeStubContext({ verify: 550_000, compile: 5_000, tlc: 550_000 });
  const overrunResult = await runTlcSafety(overrun.context, ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
    timeoutMs: 900_000,
    requireQuintVerify: true,
    checkClockEdges: false,
    nowMs: overrun.nowMs,
  });
  assert.equal(overrunResult.ok, false);
  assert.equal(overrunResult.reason, "tlc_timeout");
  const tlcCall = overrun.calls.find((entry) => entry.phase === "tlc");
  assert.equal(tlcCall?.timeoutMs, 345_000);

  // Exhausted at exact boundary in phase 1 (900s) => phase 2 MUST NOT launch.
  const exhausted = makeStubContext({ verify: 900_000, compile: 5_000, tlc: 100_000 });
  const exhaustedResult = await runTlcSafety(exhausted.context, ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
    timeoutMs: 900_000,
    requireQuintVerify: true,
    checkClockEdges: false,
    nowMs: exhausted.nowMs,
  });
  assert.equal(exhaustedResult.ok, false);
  assert.equal(exhaustedResult.reason, "tlc_timeout");
  assert.equal(exhausted.calls.some((entry) => entry.phase !== "verify"), false);

  // Within budget: both phases (350s + 5s + 330s = 685s) complete inside 900s => ok with both proofs complete.
  const within = makeStubContext({ verify: 350_000, compile: 5_000, tlc: 330_000 });
  const withinResult = await runTlcSafety(within.context, ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
    timeoutMs: 900_000,
    requireQuintVerify: true,
    checkClockEdges: false,
    nowMs: within.nowMs,
  });
  assert.equal(withinResult.ok, true);
  assert.equal(withinResult.quintVerifyWallMs, 350_000);
  assert.equal(withinResult.tlcWallMs, 330_000);
  assert.equal(withinResult.wallMs, 685_000);
  assert.equal(within.calls.map((entry) => entry.phase).join(","), "verify,compile,tlc");
  } finally {
    rmSync(fakeQuintHome, { recursive: true, force: true });
  }
});
