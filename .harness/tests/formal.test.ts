import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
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
import { auditTraceText } from "../lib/formal.ts";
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
  assert.ok(auditMutantSource(anchorless, ["Safety"], []).some((finding) => finding.reason === "invariant_anchor_missing"));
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
  assert.equal(config.mutants.length, 11);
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
