import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import formalChecks from "../checks/formal.ts";
import {
  auditMutantLimits,
  auditMutantSource,
  auditProductionGate,
  loadFixtureConfig,
  loadFormalConfig,
} from "../lib/formal-config.ts";
import {
  auditTraceText,
  quintRunNamesViolation,
  runTlcSafety,
  verifyExecutableClockSchedule,
} from "../lib/formal.ts";
import { runFixtureCase } from "../lib/formal-fixtures.ts";
import { canonicalizeItf, detectHostPathReasons, hasVolatileMetadata } from "../lib/formal-trace.ts";
import { TimeoutError, makeContext } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";
import type { HarnessContext, ProcessResult, RunOptions } from "../lib/types.ts";

function toolMsg(code: number, kind: number, body: string): string {
  return `@!@!@STARTMSG ${String(code)}:${String(kind)} @!@!@\n${body}\n@!@!@ENDMSG ${String(code)} @!@!@`;
}

const tlcStats = { queue: 0, distinct: 5, initial: 1, generated: 10, diameter: 2, duration: 2, worker: 0 };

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
  assert.equal(config.invariants.length, 10);
  assert.equal(config.witnesses.length, 11);
  assert.equal(config.mutants.length, 13);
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

test("verifyExecutableClockSchedule runs ClockStartsAtZero in isolation before reachability and shares one monotonic budget", async () => {
  const fakeQuintHome = mkdtempSync(path.join(tmpdir(), "symmetry-clock-iso-"));
  try {
    const fakeJarDir = path.join(fakeQuintHome, "apalache-dist-0.62.4", "apalache", "lib");
    mkdirSync(fakeJarDir, { recursive: true });
    writeFileSync(path.join(fakeJarDir, "apalache.jar"), "");
    const baseContext = makeContext(ROOT, { env: { QUINT_HOME: fakeQuintHome } });
    const cfgs: string[] = [];
    const timeouts: number[] = [];
    let clockMs = 1000;
    const okFrames = [
      toolMsg(2193, 0, "Model checking completed. No error has been found."),
      toolMsg(2199, 0, "1 states generated, 1 distinct states found, 0 states left on queue."),
      toolMsg(2194, 0, "The depth of the complete state graph search is 1."),
    ].join("\n");
    const reachFrames = [
      toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated."),
      ...Array.from({ length: 9 }, (_, i) => toolMsg(2217, 4, `${String(i + 1)}: <step>\nclock = ${String(i)}`)),
    ].join("\n");
    const state = Array.from({ length: 9 }, (_, i) => [i + 1, { clock: i }]);
    const reachTrace = { vars: ["clock"], counterexample: {
      state, action: state.slice(1).map((next, i) => [state[i], { name: "Step" }, next]),
    } };

    const makeCtx = (initFails: boolean): HarnessContext => ({
      ...baseContext,
      async run(command: string, args: readonly string[], options?: RunOptions): Promise<ProcessResult> {
        const mk = (code: number, stdout: string): ProcessResult => ({
          command,
          args: [...args],
          code,
          signal: null,
          stdout,
          stderr: "",
          timedOut: false,
          durationMs: 100,
        });
        if (args.includes("compile")) {
          clockMs += 1000;
          return mk(0, "---- MODULE stub ----\nVARIABLE clock\n====\n");
        }
        timeouts.push(options?.timeoutMs ?? 0);
        clockMs += 2000;
        const dir = options?.cwd ?? "";
        const cfgText = readFileSync(path.join(dir, "stub.cfg"), "utf8");
        cfgs.push(cfgText);
        const statsFile = path.join(dir, "tlc_stats.json");
        const traceFile = path.join(dir, "tlc_trace.json");
        const meta = path.join(dir, "meta");
        assert.equal(existsSync(statsFile), false, "a previous phase's stats cannot be reused");
        assert.equal(existsSync(traceFile), false, "a previous phase's trace cannot be reused");
        assert.equal(existsSync(meta), false, "a previous phase's state database cannot be reused");
        mkdirSync(meta);
        writeFileSync(path.join(meta, "old-state.bin"), "previous phase");
        writeFileSync(statsFile, JSON.stringify(tlcStats));
        if (cfgText.includes("PROPERTY ClockStartsAtZero")) {
          if (!initFails) return mk(0, okFrames);
          writeFileSync(traceFile, JSON.stringify({ vars: ["clock"], counterexample: { state: [[1, { clock: 29 }]], action: [] } }));
          return mk(13, toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"));
        }
        if (cfgText.includes("INVARIANT ClockScheduleNotReached")) {
          writeFileSync(traceFile, JSON.stringify(reachTrace));
          return mk(12, reachFrames);
        }
        return mk(0, okFrames);
      },
    });

    // Passing run executes 3 separate TLC invocations with ClockStartsAtZero strictly isolated from ClockScheduleNotReached.
    const pass = await verifyExecutableClockSchedule(makeCtx(false), ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
      checkAllTransitions: true,
      timeoutMs: 10_000,
      nowMs: () => clockMs,
    });
    assert.equal(pass.ok, true);
    assert.equal(cfgs.length, 3);
    assert.ok(cfgs[0]?.includes("PROPERTY ClockStartsAtZero"));
    assert.ok(!cfgs[0]?.includes("ClockScheduleNotReached"), "isolated init proof must not include ClockScheduleNotReached");
    assert.ok(cfgs[1]?.includes("INVARIANT ClockScheduleNotReached"));
    assert.ok(!cfgs[1]?.includes("ClockStartsAtZero"), "reachability proof must remain separate from ClockStartsAtZero");
    assert.ok(cfgs[2]?.includes("PROPERTY ClockEdgeProperty"));
    assert.deepEqual(timeouts, [9000, 7000, 5000]);

    // Nonzero initial clock fails in phase 1 as clock_init_nonzero without ever launching reachability.
    cfgs.length = 0;
    clockMs = 1000;
    const failInit = await verifyExecutableClockSchedule(makeCtx(true), ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
      checkAllTransitions: true,
      timeoutMs: 10_000,
      nowMs: () => clockMs,
    });
    assert.equal(failInit.ok, false);
    assert.equal(failInit.reason, "clock_init_nonzero");
    assert.equal(cfgs.length, 1);
  } finally {
    rmSync(fakeQuintHome, { recursive: true, force: true });
  }
});

test("runTlcSafety enforces one shared monotonic deadline across quint verify and direct TLC", async () => {
  const fakeQuintHome = mkdtempSync(path.join(tmpdir(), "symmetry-quint-home-"));
  try {
    const fakeJarDir = path.join(fakeQuintHome, "apalache-dist-0.62.4", "apalache", "lib");
    mkdirSync(fakeJarDir, { recursive: true });
    writeFileSync(path.join(fakeJarDir, "apalache.jar"), "");
    const baseContext = makeContext(ROOT, { env: { QUINT_HOME: fakeQuintHome } });
    const verifyOk = { stage: "verifying", status: "ok", errors: [], invariants: [] };
    const tlcOk = [
      toolMsg(2193, 0, "Model checking completed. No error has been found."),
      toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
      toolMsg(2194, 0, "The depth of the complete state graph search is 2."),
      toolMsg(2186, 0, "Finished in 853ms at (2026-12-23)"),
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
          if (phase === "verify") {
            const out = args.find((arg) => arg.startsWith("--out="));
            if (out) writeFileSync(out.slice("--out=".length), JSON.stringify(verifyOk));
            return mkResult(0, "");
          }
          if (phase === "compile") return mkResult(0, "---- MODULE stub ----\nVARIABLE clock\n====\n");
          writeFileSync(path.join(options?.cwd ?? "", "tlc_stats.json"), JSON.stringify(tlcStats));
          return mkResult(0, tlcOk);
        },
      };
      return { context, calls, nowMs: () => clockMs };
    };

    const overrun = makeStubContext({ verify: 550_000, compile: 5_000, tlc: 550_000 });
    const overrunResult = await runTlcSafety(overrun.context, ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
      timeoutMs: 900_000,
      requireQuintVerify: true,
      checkClockEdges: false,
      nowMs: overrun.nowMs,
    });
    assert.equal(overrunResult.ok, false);
    assert.equal(overrunResult.reason, "tlc_timeout");
    assert.equal(overrun.calls.find((entry) => entry.phase === "tlc")?.timeoutMs, 345_000);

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

    const within = makeStubContext({ verify: 350_000, compile: 5_000, tlc: 330_000 });
    const withinResult = await runTlcSafety(within.context, ROOT, "specs/quint/run_fence.qnt", "0.62.4", {
      timeoutMs: 900_000,
      requireQuintVerify: true,
      checkClockEdges: false,
      nowMs: within.nowMs,
    });
    assert.equal(withinResult.ok, true);
    assert.equal(withinResult.tlcDurationMs, 2000);
    assert.equal(withinResult.quintVerifyWallMs, 350_000);
    assert.equal(withinResult.tlcWallMs, 330_000);
    assert.equal(withinResult.wallMs, 685_000);
  } finally {
    rmSync(fakeQuintHome, { recursive: true, force: true });
  }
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
