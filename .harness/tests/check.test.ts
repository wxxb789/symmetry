import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import test, { type TestContext } from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { GROUPS, parseArgs } from "../check.ts";
import daemonChecks from "../checks/daemon.ts";
import { makeContext, runProcess } from "../lib/process.ts";
import { executeChecks, renderHuman } from "../lib/report.ts";
import type { Check, ProcessResult } from "../lib/types.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const CHECK = path.join(ROOT, ".harness", "check.ts");

interface JsonPayload {
  schema_version: number;
  ok: boolean;
  partial: string[];
  checks: Array<{ id: string; status: string; detail: string; ms: number }>;
}

function harness(args: readonly string[], cwd: string): Promise<ProcessResult> {
  return runProcess(process.execPath, [CHECK, ...args], { cwd, timeoutMs: 120000 });
}

function tempDirectory(t: TestContext): string {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-harness-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  return directory;
}

test("--list resolves the repo root from the root, a subdirectory and the OS temp directory", async (t) => {
  const outside = tempDirectory(t);
  for (const cwd of [ROOT, path.join(ROOT, "frontend"), outside]) {
    const result = await harness(["--list"], cwd);
    assert.equal(result.code, 0, `${cwd}: ${result.stderr}`);
    for (const group of Object.keys(GROUPS)) assert.ok(result.stdout.includes(group), `${cwd} lists ${group}`);
    assert.match(result.stdout, /hygiene\.eol/);
  }
});

test("--json emits the schema from any cwd and suppresses human output", async (t) => {
  const outside = tempDirectory(t);
  const releaseIds = GROUPS.release;
  assert.ok(releaseIds);
  for (const cwd of [ROOT, outside]) {
    const result = await harness(["--json", "--group", "release"], cwd);
    assert.equal(result.code, 0, `${cwd}: ${result.stderr}`);
    const payload = JSON.parse(result.stdout) as JsonPayload;
    assert.equal(payload.schema_version, 1);
    assert.equal(payload.ok, true);
    assert.deepEqual(payload.partial, []);
    assert.ok(Array.isArray(payload.checks) && payload.checks.length > 0);
    assert.deepEqual(
      payload.checks.map((entry) => entry.id),
      releaseIds,
    );
    for (const entry of payload.checks) {
      assert.equal(entry.status, "PASS");
      assert.equal(typeof entry.ms, "number");
    }
    assert.ok(!result.stdout.includes("GATE:"));
  }
});

test("bad invocations exit 2 with usage on stderr and run nothing", async () => {
  const cases: string[][] = [
    ["--bogus"],
    ["--group", "missing"],
    ["--group", "hygiene", "--group", "release"],
    ["--help", "--json"],
    ["--list", "--group", "hygiene"],
    ["--list", "--json"],
    ["--group"],
    ["--group", "--json"],
    ["--json", "--json"],
  ];
  for (const args of cases) {
    const result = await harness(args, ROOT);
    assert.equal(result.code, 2, `${args.join(" ")}: ${result.stderr}`);
    assert.equal(result.stdout, "", args.join(" "));
    assert.match(result.stderr, /usage:/);
  }
});

test("--help alone prints usage and exits 0", async () => {
  const result = await harness(["--help"], ROOT);
  assert.equal(result.code, 0);
  assert.match(result.stdout, /usage: bun run \.harness\/check\.ts/);
});

test("parseArgs accepts --group=value and rejects conflicting combinations", () => {
  assert.deepEqual(parseArgs(["--group=release", "--json"]), { group: "release", list: false, json: true, help: false });
  assert.throws(() => parseArgs(["--group", "a", "--group", "b"]), /duplicate argument/);
  assert.throws(() => parseArgs(["--list", "--json"]), /cannot be combined/);
  assert.throws(() => parseArgs(["--help", "--group", "release"]), /cannot be combined/);
});

test("required checks rewrite SKIP and BOUNDARY to FAIL before the verdict", async () => {
  const checks: Check[] = [
    { id: "fake.pass", title: "pass", group: "fake", run: () => ({ status: "PASS" }) },
    { id: "fake.skip", title: "skip", group: "fake", run: () => ({ status: "SKIP", detail: "missing tool" }) },
    { id: "fake.boundary", title: "boundary", group: "fake", run: () => ({ status: "BOUNDARY", detail: "linux only" }) },
  ];
  const outcome = await executeChecks(checks, makeContext(ROOT));
  assert.equal(outcome.ok, false);
  assert.deepEqual(
    outcome.results.map((entry) => entry.status),
    ["PASS", "FAIL", "FAIL"],
  );
  assert.deepEqual(outcome.partial, []);
});

test("the Windows process-tree witness reports BOUNDARY off Windows", async () => {
  const check = daemonChecks.find((entry) => entry.id === "daemon.process-tree");
  assert.ok(check);
  const outcome = await check.run(makeContext(ROOT, { platform: "linux" }));
  assert.equal(outcome.status, "BOUNDARY");
  assert.match(outcome.detail ?? "", /Windows/);
});

test("optional checks may skip with a partial gate, but an optional failure still fails", async () => {
  const optionalSkip = await executeChecks(
    [
      { id: "fake.required", title: "required", group: "fake", run: () => ({ status: "PASS" }) },
      { id: "fake.optional", title: "optional", group: "fake", run: () => ({ status: "SKIP", detail: "not here" }) },
    ],
    makeContext(ROOT),
    { required: ["fake.required"] },
  );
  assert.equal(optionalSkip.ok, true);
  assert.deepEqual(optionalSkip.partial, ["fake.optional"]);
  assert.match(renderHuman({ title: "partial", ...optionalSkip }), /GATE: PASS \(partial: fake\.optional\)/);

  const optionalFailure = await executeChecks(
    [
      { id: "fake.required", title: "required", group: "fake", run: () => ({ status: "PASS" }) },
      { id: "fake.optional", title: "optional", group: "fake", run: () => ({ status: "FAIL" }) },
    ],
    makeContext(ROOT),
    { required: ["fake.required"] },
  );
  assert.equal(optionalFailure.ok, false);
  assert.equal(optionalFailure.results.at(1)?.status, "FAIL");
});

test("a throwing check fails and zero executed checks fail the gate", async () => {
  const throwing = await executeChecks(
    [{ id: "fake.throw", title: "throw", group: "fake", run: () => Promise.reject(new Error("boom")) }],
    makeContext(ROOT),
  );
  assert.equal(throwing.ok, false);
  assert.equal(throwing.results.at(0)?.status, "FAIL");
  assert.match(throwing.results.at(0)?.detail ?? "", /boom/);

  const empty = await executeChecks([], makeContext(ROOT));
  assert.equal(empty.ok, false);
  assert.equal(empty.results.length, 0);
  const human = renderHuman({ title: "empty", ...empty });
  assert.match(human, /no checks executed/);
  assert.match(human, /GATE: FAIL/);
});

test("timing is reported slowest first", async () => {
  const outcome = await executeChecks(
    [
      { id: "fast", title: "fast", group: "fake", run: async () => ({ status: "PASS" }) },
      {
        id: "slow",
        title: "slow",
        group: "fake",
        run: async () => {
          // Real delay: the runner measures wall-clock time with performance.now().
          await delay(20);
          return { status: "PASS" };
        },
      },
    ],
    makeContext(ROOT),
  );
  const human = renderHuman({ title: "timing", ...outcome });
  const timing = human.slice(human.indexOf("Timing (slowest first):"));
  assert.ok(timing.indexOf("slow") < timing.indexOf("fast"), human);
});
