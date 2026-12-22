import assert from "node:assert/strict";
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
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
  parseTlcSeconds,
  quintRunNamesViolation,
  runWitnessCandidate,
  verifyExecutableClockSchedule,
} from "../lib/formal.ts";
import { runFixtureCase } from "../lib/formal-fixtures.ts";
import { canonicalizeItf, detectHostPathReasons, hasVolatileMetadata } from "../lib/formal-trace.ts";
import { makeContext } from "../lib/process.ts";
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
  assert.equal(authority.witnesses.length, 8);
  assert.equal(authority.mutants.length, 30);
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

test("composed bounds, ReadonlyRuns>=2, and executable clock schedule fail closed on negative fixtures", async () => {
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

  // Executable clock schedule + witness domain checks against the real Quint evaluator.
  const context = makeContext(ROOT);
  const posFence = await verifyExecutableClockSchedule(context, ROOT, path.posix.join("specs/quint", fence.safetySpec));
  assert.equal(posFence.ok, true, posFence.detail);
  const posAuthority = await verifyExecutableClockSchedule(context, ROOT, path.posix.join("specs/quint", authority.safetySpec));
  assert.equal(posAuthority.ok, true, posAuthority.detail);

  const scratch = mkdtempSync(path.join(tmpdir(), "symmetry-formal-neg-"));
  try {
    cpSync(path.join(ROOT, "specs/quint"), path.join(scratch, "specs/quint"), { recursive: true });
    const scratchAuth = path.join(scratch, "specs/quint/run_authority.qnt");

    // Must reject nextClockTick that keeps a ClockTicks reference but skips required tick 21.
    writeFileSync(
      scratchAuth,
      authoritySpec.replace("nextClockTickFrom(ClockTicks, MaxClock, now)", "nextClockTickFrom(ClockTicks.exclude(Set(21)), MaxClock, now)"),
    );
    const skippedTick = await verifyExecutableClockSchedule(context, scratch, "specs/quint/run_authority.qnt");
    assert.equal(skippedTick.ok, false);
    assert.equal(skippedTick.reason, "clock_schedule_mismatch");

    // Must reject advance_clock jumping to MaxClock with nextClockTick(clock) only in a comment.
    writeFileSync(
      scratchAuth,
      authoritySpec.replace(
        "action advance_clock: bool = advance_clock_for(nextClockTick(clock))",
        "action advance_clock: bool = advance_clock_for(MaxClock) // nextClockTick(clock)",
      ),
    );
    const commentedClock = await verifyExecutableClockSchedule(context, scratch, "specs/quint/run_authority.qnt");
    assert.equal(commentedClock.ok, false);
    assert.equal(commentedClock.reason, "clock_schedule_mismatch");

    // Must reject step action when advance_clock is commented out / disconnected.
    writeFileSync(
      scratchAuth,
      authoritySpec.replace("crash_requeue, advance_clock, daemon_restart,", "crash_requeue, // advance_clock\n    daemon_restart,"),
    );
    const disconnectedStep = await verifyExecutableClockSchedule(context, scratch, "specs/quint/run_authority.qnt");
    assert.equal(disconnectedStep.ok, false);
    assert.equal(disconnectedStep.reason, "clock_schedule_mismatch");

    // Must-fail one-reader fixture: reducing ReadonlyRuns to Set("r3") prevents contention witness from bypassing its domain.
    writeFileSync(scratchAuth, oneReaderSpec);
    const oneReaderWitness = await runWitnessCandidate(context, scratch, "specs/quint/run_authority_witnesses.qnt", {
      name: "WitnessWriterContentionReadersProceed",
      seed: 1,
      maxSteps: 12,
      init: "init_w",
      step: "step_w",
    });
    assert.equal(oneReaderWitness.ok, false);
    assert.equal(oneReaderWitness.reason, "witness_unreached");
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
}, 120_000);
