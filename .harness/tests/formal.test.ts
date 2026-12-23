import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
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
import {
  EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR,
  EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
  EC_TLC_PROPERTY_VIOLATED_INITIAL,
  EC_TLC_TEMPORAL_PROPERTY_VIOLATED,
  checkQuintVerifyWrapperStatus,
  classifyTlcResult,
  formatTlcDuration,
  mapClockEdgePropertyVerdict,
  mapClockInitVerdict,
  mapClockReachVerdict,
  matchesExpectedTlcViolation,
  parseTlcDurationMs,
  parseTlcToolStream,
} from "../lib/formal-tlc.ts";
import type { TlcProcessInput, TlcVerdictKind } from "../lib/formal-tlc.ts";
import { runFixtureCase } from "../lib/formal-fixtures.ts";
import { canonicalizeItf, detectHostPathReasons, hasVolatileMetadata } from "../lib/formal-trace.ts";
import { TimeoutError, makeContext } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";
import type { HarnessContext, ProcessResult, RunOptions } from "../lib/types.ts";

function toolMsg(code: number, kind: number, body: string): string {
  return `@!@!@STARTMSG ${String(code)}:${String(kind)} @!@!@\n${body}\n@!@!@ENDMSG ${String(code)} @!@!@`;
}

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

test("TLC duration parsing handles milliseconds, seconds, minutes, and hours", () => {
  assert.equal(parseTlcDurationMs("Finished in 853ms at (2026-12-23)"), 853);
  assert.equal(formatTlcDuration(853), "853ms");
  assert.equal(formatTlcDuration(0), "0s");
  assert.equal(formatTlcDuration(3000), "3s");
  assert.equal(formatTlcDuration(1250), "1.25s");
  assert.equal(parseTlcDurationMs("Finished in 3s at (2026-12-19)"), 3000);
  assert.equal(parseTlcDurationMs("Finished in 01min 12s at (2026-12-19)"), 72000);
  assert.equal(parseTlcDurationMs("Finished in 1h 02min 03s at (2026-12-19)"), 3723000);
  assert.equal(parseTlcDurationMs("no duration here"), 0);
});

test("classifyTlcResult table-driven matrix enforces fail-closed -tool verdict classification", () => {
  const okFrames = [
    toolMsg(2193, 0, "Model checking completed. No error has been found."),
    toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
    toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
    toolMsg(2186, 0, "Finished in 853ms at (2026-12-23)"),
  ].join("\n");

  const matrix: Array<{
    name: string;
    input: TlcProcessInput;
    expectedKind: TlcVerdictKind;
    expectedReason: string;
    expectedInvariant?: string;
    expectedProperty?: string;
    expectedDurationMs?: number;
  }> = [
    {
      name: "clean completion with empty queue and sub-second duration",
      input: { code: 0, stdout: okFrames, stderr: "" },
      expectedKind: "ok",
      expectedReason: "",
      expectedDurationMs: 853,
    },
    {
      name: "unframed output with exit 0 fails closed as unparsed",
      input: {
        code: 0,
        stdout:
          "Model checking completed. No error has been found.\n10 states generated, 5 distinct states found, 0 states left on queue.\nThe depth of the complete state graph search is 3.",
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "framed exit 0 missing completion proof fails closed as unparsed",
      input: { code: 0, stdout: toolMsg(2262, 0, "TLC2 Version 2026"), stderr: "" },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "unframed violation text with exit 12 fails closed as unparsed",
      input: { code: 12, stdout: "Invariant Safety is violated.", stderr: "" },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "success message with bad exit code fails closed as bad_exit",
      input: { code: 1, stdout: okFrames, stderr: "" },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "non-empty state queue with exit 0 fails closed as non_empty_queue",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 2 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "non_empty_queue",
      expectedReason: "tlc_non_empty_queue",
    },
    {
      name: "invariant violation mixed with EC 1000 error frame (exit 12) fails closed as mixed_error",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(1000, 1, "TLC threw an unexpected exception."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "invariant violation mixed with EC 1000 error frame (exit 75) fails closed as mixed_error",
      input: {
        code: 75,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(1000, 1, "TLC threw an unexpected exception."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "property violation mixed with EC 1000 error frame fails closed as mixed_error",
      input: {
        code: 13,
        stdout: [
          toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
          toolMsg(1000, 1, "TLC threw an unexpected exception."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "exit 0 paired with error frame fails closed as mixed_error",
      input: {
        code: 0,
        stdout: `${okFrames}\n${toolMsg(1000, 1, "TLC threw an unexpected exception.")}`,
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "violation frame with mismatched exit code fails closed as bad_exit",
      input: {
        code: 13,
        stdout: toolMsg(2110, 1, "Invariant Safety is violated."),
        stderr: "",
      },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "timeout fails closed as timeout",
      input: { code: null, stdout: okFrames, stderr: "timed out", timedOut: true },
      expectedKind: "timeout",
      expectedReason: "tlc_timeout",
    },
    {
      name: "clean deadlock (exit 11 + EC 2114)",
      input: {
        code: 11,
        stdout: `${toolMsg(2114, 1, "Deadlock reached.")}\n${toolMsg(2121, 1, "The behavior up to this point is:")}`,
        stderr: "",
      },
      expectedKind: "deadlock",
      expectedReason: "deadlock",
    },
    {
      name: "JVM OutOfMemoryError fails closed as oom",
      input: { code: 1, stdout: "", stderr: "java.lang.OutOfMemoryError: Java heap space" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "TLC EC 1001 OOM fails closed as oom",
      input: { code: 153, stdout: toolMsg(1001, 1, "TLC ran out of memory."), stderr: "" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "TLC EC 1002 init OOM fails closed as oom",
      input: { code: 153, stdout: toolMsg(1002, 1, "Too many initial states."), stderr: "" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "TLC EC 1003 liveness OOM fails closed as oom",
      input: { code: 153, stdout: toolMsg(1003, 1, "Liveness out of memory."), stderr: "" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "SANY syntax error (exit 150 + EC 3002) fails closed as syntax_error",
      input: { code: 150, stdout: toolMsg(3002, 1, "Parsing or semantic analysis failed."), stderr: "" },
      expectedKind: "syntax_error",
      expectedReason: "tlc_syntax_error",
    },
    {
      name: "CFG parse error (exit 151 + EC 5002) fails closed as syntax_error",
      input: { code: 151, stdout: toolMsg(5002, 1, "Config syntax error."), stderr: "" },
      expectedKind: "syntax_error",
      expectedReason: "tlc_syntax_error",
    },
    {
      name: "runtime eval error (exit 75 + EC 1000) fails closed as runtime_error",
      input: { code: 75, stdout: toolMsg(1000, 1, "TLC threw an unexpected exception."), stderr: "" },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "runtime division error (exit 255 + EC 2179) fails closed as runtime_error",
      input: { code: 255, stdout: toolMsg(2179, 1, "The second argument of \\div is 0."), stderr: "" },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "unknown exit code with framed non-error output fails closed as unknown_exit",
      input: { code: 42, stdout: toolMsg(2185, 0, "Starting..."), stderr: "" },
      expectedKind: "unknown_exit",
      expectedReason: "tlc_unknown_exit",
    },
    {
      name: "unknown exit code with empty output fails closed as unknown_exit",
      input: { code: 137, stdout: "", stderr: "" },
      expectedKind: "unknown_exit",
      expectedReason: "tlc_unknown_exit",
    },
    {
      name: "clean invariant violation (exit 12 + EC 2110)",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2121, 1, "The behavior up to this point is:"),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
          toolMsg(2217, 4, "2: <q_step>\nx = 2"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "invariant_violation",
      expectedReason: "invariant_violation",
      expectedInvariant: "Safety",
    },
    {
      name: "clean initial property violation (exit 13 + EC 2108)",
      input: {
        code: 13,
        stdout: toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
        stderr: "",
      },
      expectedKind: "property_violation",
      expectedReason: "property_violation",
      expectedProperty: "ClockStartsAtZero",
    },
    {
      name: "clean action property violation (exit 13 + EC 2112)",
      input: {
        code: 13,
        stdout: toolMsg(2112, 1, "Action property ClockEdgeProperty is violated."),
        stderr: "",
      },
      expectedKind: "property_violation",
      expectedReason: "property_violation",
      expectedProperty: "ClockEdgeProperty",
    },
    {
      name: "clean temporal property violation with EC 2264 companion (exit 13 + EC 2116)",
      input: {
        code: 13,
        stdout: [
          toolMsg(2116, 1, "Temporal property Liveness was violated."),
          toolMsg(2264, 1, "Counterexample trace follows:"),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "property_violation",
      expectedReason: "property_violation",
      expectedProperty: "Liveness",
    },
    {
      name: "action property evaluation failure (exit 13 + EC 2113) fails closed as runtime_error",
      input: {
        code: 13,
        stdout: toolMsg(2113, 1, "Evaluating action property ClockEdgeProperty failed."),
        stderr: "",
      },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "unterminated STARTMSG error appended after valid ok frames fails closed as unparsed",
      input: {
        code: 0,
        stdout: `${okFrames}\n@!@!@STARTMSG 1000:1 @!@!@\nTLC threw an unexpected exception.`,
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "contradictory EC 2199 stats with later non-empty queue fails closed as non_empty_queue",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2199, 0, "12 states generated, 6 distinct states found, 3 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "non_empty_queue",
      expectedReason: "tlc_non_empty_queue",
    },
    {
      name: "quoted OutOfMemoryError inside trace state frame does NOT misclassify violation as OOM",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2121, 1, "The behavior up to this point is:"),
          toolMsg(2217, 4, '1: <Initial predicate>\nerr = "OutOfMemoryError"'),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "invariant_violation",
      expectedReason: "invariant_violation",
      expectedInvariant: "Safety",
    },
    {
      name: "HotSpot native memory allocation failure fails closed as oom",
      input: {
        code: 1,
        stdout: "",
        stderr: "# Native memory allocation (mmap) failed to map 1073741824 bytes for committing reserved memory.",
      },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "malformed STARTMSG 1000:x remnant after valid ok frames fails closed as unparsed",
      input: {
        code: 0,
        stdout: `${okFrames}\n@!@!@STARTMSG 1000:x @!@!@\nTLC threw an unexpected exception.\n@!@!@ENDMSG 1000 @!@!@`,
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "corrupted comma-only states left on queue fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, , states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
  ];

  for (const entry of matrix) {
    const verdict = classifyTlcResult(entry.input);
    assert.equal(verdict.kind, entry.expectedKind, `${entry.name}: kind`);
    assert.equal(verdict.reason, entry.expectedReason, `${entry.name}: reason`);
    if (entry.expectedInvariant !== undefined) {
      assert.equal(verdict.violatedInvariant, entry.expectedInvariant, `${entry.name}: invariant`);
    }
    if (entry.expectedProperty !== undefined) {
      assert.equal(verdict.violatedProperty, entry.expectedProperty, `${entry.name}: property`);
    }
    if (entry.expectedDurationMs !== undefined) {
      assert.equal(verdict.tlcDurationMs, entry.expectedDurationMs, `${entry.name}: durationMs`);
    }
    // None of the abnormal failures may ever match an expected violation.
    if (entry.expectedKind !== "invariant_violation") {
      assert.equal(
        matchesExpectedTlcViolation(verdict, {
          kind: "invariant_violation",
          name: "Safety",
          messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
        }),
        false,
        `${entry.name} must never match expected invariant_violation`,
      );
    }
    if (entry.expectedKind !== "property_violation") {
      assert.equal(
        matchesExpectedTlcViolation(verdict, {
          kind: "property_violation",
          name: "ClockStartsAtZero",
          messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL,
        }),
        false,
        `${entry.name} must never match expected property_violation`,
      );
    }
  }

  // Exact name + exact EC messageCode match required for expected violations.
  const safetyViol = classifyTlcResult({ code: 12, stdout: toolMsg(2110, 1, "Invariant Safety is violated."), stderr: "" });
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    true,
  );
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "invariant_violation",
      name: "Other",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
  );
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "property_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
  );
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, { kind: "invariant_violation", name: "Safety", messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL }),
    false,
  );
  const temporalViol = classifyTlcResult({ code: 13, stdout: toolMsg(2116, 1, "Temporal property Liveness was violated."), stderr: "" });
  assert.equal(
    matchesExpectedTlcViolation(temporalViol, { kind: "property_violation", name: "Liveness", messageCode: EC_TLC_TEMPORAL_PROPERTY_VIOLATED }),
    true,
  );
  // Malformed frame boundaries rejected explicitly by parseTlcToolStream.
  assert.ok(parseTlcToolStream("@!@!@ENDMSG 2193 @!@!@").malformedDetail !== null);
  assert.ok(parseTlcToolStream("@!@!@STARTMSG 2193:0 @!@!@\nhi\n@!@!@ENDMSG 2194 @!@!@").malformedDetail !== null);
  assert.ok(parseTlcToolStream(`${okFrames}\n@!@!@STARTMSG 1000:x @!@!@`).malformedDetail !== null);

  // Direct TLC counterexample depth must come only from validated EC 2217 frames, not unframed `State N:` text.
  const unframedDepth = classifyTlcResult({
    code: 12,
    stdout: `${toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated.")}\nState 9:\nclock = 30`,
    stderr: "",
  });
  assert.equal(unframedDepth.counterexampleDepth, 0);
  assert.equal(mapClockReachVerdict(unframedDepth, "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");

  // quint verify wrapper check is pass/fail only: requires clean completion + 0 states left on queue,
  // and NEVER returns invariant_violation or deadlock on non-zero exit (even with Deadlock/Invariant text).
  const qvOk = [
    "Model checking completed. No error has been found.",
    "4 states generated, 3 distinct states found, 0 states left on queue.",
    "The depth of the complete state graph search is 3.",
    "[ok] No violation found (1565ms).",
  ].join("\n");
  assert.equal(checkQuintVerifyWrapperStatus({ code: 0, stdout: qvOk, stderr: "" }).ok, true);
  assert.equal(
    checkQuintVerifyWrapperStatus({ code: 0, stdout: qvOk.replace("0 states left on queue", "2 states left on queue"), stderr: "" }).reason,
    "tlc_non_empty_queue",
  );
  assert.equal(
    checkQuintVerifyWrapperStatus({
      code: 1,
      stdout: "Error: Deadlock reached.\nTLC threw an unexpected exception.",
      stderr: "",
    }).reason,
    "quint_verify_failed",
  );
  assert.equal(
    checkQuintVerifyWrapperStatus({
      code: 75,
      stdout: "Invariant Safety is violated.\nTLC threw an unexpected exception.",
      stderr: "",
    }).reason,
    "quint_verify_failed",
  );
});

test("clock schedule mappers isolate ClockStartsAtZero from reachability and edge proofs", () => {
  const okOut = [
    toolMsg(2193, 0, "Model checking completed. No error has been found."),
    toolMsg(2199, 0, "1 states generated, 1 distinct states found, 0 states left on queue."),
    toolMsg(2194, 0, "The depth of the complete state graph search is 1."),
  ].join("\n");
  const initFail = classifyTlcResult({
    code: 13,
    stdout: toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
    stderr: "",
  });
  assert.equal(initFail.messageCode, EC_TLC_PROPERTY_VIOLATED_INITIAL);
  assert.equal(mapClockInitVerdict(initFail, "spec.qnt").reason, "clock_init_nonzero");
  // EC 2112 (action property) naming ClockStartsAtZero must NOT satisfy clock_init_nonzero (requires EC 2108).
  const wrongEcInit = classifyTlcResult({
    code: 13,
    stdout: toolMsg(2112, 1, "Action property ClockStartsAtZero is violated."),
    stderr: "",
  });
  assert.equal(wrongEcInit.messageCode, EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR);
  assert.equal(mapClockInitVerdict(wrongEcInit, "spec.qnt").reason, "property_violation");
  assert.equal(mapClockInitVerdict(classifyTlcResult({ code: 0, stdout: okOut, stderr: "" }), "spec.qnt").ok, true);

  // Reachability check expects ClockScheduleNotReached violation at depth === ticks.length + 1.
  const fullReachOut = [
    toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated."),
    toolMsg(2217, 4, "1: <Initial predicate>"),
    toolMsg(2217, 4, "2: <ClockEdgeStep>"),
    toolMsg(2217, 4, "3: <ClockEdgeStep>"),
  ].join("\n");
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 12, stdout: fullReachOut, stderr: "" }), "spec.qnt", [10, 30]).ok, true);
  assert.equal(
    mapClockReachVerdict(
      classifyTlcResult({ code: 12, stdout: toolMsg(2107, 1, "Invariant ClockScheduleNotReached is violated by the initial state:"), stderr: "" }),
      "spec.qnt",
      [10, 30],
    ).reason,
    "clock_schedule_mismatch",
  );
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 0, stdout: okOut, stderr: "" }), "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");

  // Edge check maps ClockEdgeProperty to clock_schedule_mismatch and never conflates syntax/runtime/OOM/mixed errors.
  const edgeFail = classifyTlcResult({ code: 13, stdout: toolMsg(2112, 1, "Action property ClockEdgeProperty is violated."), stderr: "" });
  assert.equal(mapClockEdgePropertyVerdict(edgeFail, "spec.qnt").reason, "clock_schedule_mismatch");
  const mixed = classifyTlcResult({
    code: 13,
    stdout: `${toolMsg(2112, 1, "Action property ClockEdgeProperty is violated.")}\n${toolMsg(1000, 1, "TLC threw an unexpected exception.")}`,
    stderr: "",
  });
  assert.equal(mapClockEdgePropertyVerdict(mixed, "spec.qnt").reason, "tlc_mixed_error");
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
      ...Array.from({ length: 9 }, (_, i) => toolMsg(2217, 4, `${String(i + 1)}: <step>`)),
    ].join("\n");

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
        const cfgText = readFileSync(path.join(options?.cwd ?? "", "stub.cfg"), "utf8");
        cfgs.push(cfgText);
        if (cfgText.includes("PROPERTY ClockStartsAtZero")) {
          return initFails
            ? mk(13, toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"))
            : mk(0, okFrames);
        }
        if (cfgText.includes("INVARIANT ClockScheduleNotReached")) {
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
    const verifyOk = [
      "Model checking completed. No error has been found.",
      "10 states generated, 5 distinct states found, 0 states left on queue.",
      "The depth of the complete state graph search is 2.",
      "[ok] No violation found (120ms).",
    ].join("\n");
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
          if (phase === "verify") return mkResult(0, verifyOk);
          if (phase === "compile") return mkResult(0, "---- MODULE stub ----\nVARIABLE clock\n====\n");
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
    assert.equal(withinResult.tlcDurationMs, 853);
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
