import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { afterEach, test } from "bun:test";
import { GROUPS, parseArgs } from "../check.ts";
import { dockerProblem } from "../lib/docker.ts";
import controlChecks from "../checks/control.ts";
import daemonChecks from "../checks/daemon.ts";
import hygieneChecks from "../checks/hygiene.ts";
import { fetchWithTimeout, runSmokeRelease } from "../checks/smoke-release.ts";
import { makeContext, MissingToolError, runProcess } from "../lib/process.ts";
import { executeChecks, renderHuman } from "../lib/report.ts";
import type { Check, HarnessContext, ProcessResult } from "../lib/types.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const CHECK = path.join(ROOT, ".harness", "check.ts");

interface JsonPayload {
  schema_version: number;
  ok: boolean;
  partial: string[];
  checks: Array<{ id: string; status: string; detail: string; ms: number }>;
}

const tempDirs: string[] = [];
afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop();
    if (dir) {
      try {
        rmSync(dir, { recursive: true, force: true });
      } catch { /* best-effort Windows temp cleanup */ }
    }
  }
});

function tempDirectory(): string {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-harness-"));
  tempDirs.push(directory);
  return directory;
}

function harness(args: readonly string[], cwd: string): Promise<ProcessResult> {
  return runProcess(process.execPath, [CHECK, ...args], { cwd, timeoutMs: 120000 });
}

test("--list resolves the repo root from the root, a subdirectory and the OS temp directory", async () => {
  const outside = tempDirectory();
  const cwds = [ROOT, path.join(ROOT, "frontend"), outside];
  const results = await Promise.all(cwds.map((cwd) => harness(["--list"], cwd)));
  cwds.forEach((cwd, index) => {
    const result = results[index];
    assert.ok(result);
    assert.equal(result.code, 0, `${cwd}: ${result.stderr}`);
    for (const group of Object.keys(GROUPS)) assert.ok(result.stdout.includes(group), `${cwd} lists ${group}`);
    assert.match(result.stdout, /hygiene\.eol/);
  });
}, 15000);

test("--json emits the schema from any cwd and suppresses human output", async () => {
  const outside = tempDirectory();
  const releaseIds = GROUPS.release;
  assert.ok(releaseIds);
  const cwds = [ROOT, outside];
  const results = await Promise.all(cwds.map((cwd) => harness(["--json", "--group", "release"], cwd)));
  cwds.forEach((cwd, index) => {
    const result = results[index];
    assert.ok(result);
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
  });
}, 120000);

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
  const results = await Promise.all(cases.map((args) => harness(args, ROOT)));
  cases.forEach((args, index) => {
    const result = results[index];
    assert.ok(result);
    assert.equal(result.code, 2, `${args.join(" ")}: ${result.stderr}`);
    assert.equal(result.stdout, "", args.join(" "));
    assert.match(result.stderr, /usage:/);
  });
}, 20000);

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

test("a failed Control test reports its seed and diagnostics and preserves the full ExUnit stdout", async () => {
  const check = controlChecks.find((entry) => entry.id === "control.test");
  assert.ok(check);
  const logPath = path.join(tempDirectory(), "exunit.log");
  const context: HarnessContext = {
    ...makeContext(ROOT, { env: { SYMMETRY_CONTROL_TEST_LOG: logPath } }),
    run: async (command, args = [], options = {}) => {
      const result = await runProcess(process.execPath, ["--eval", `
        console.error("warning: a test helper module is deprecated");
        console.log("1) test early failure hidden by later output (ExampleTest)");
        for (let i = 0; i < 400; i++) console.log("progress " + i);
        console.log("2) test shared database state (ExampleTest)");
        process.exit(2);
      `], { ...options, cwd: ROOT });
      return { ...result, command, args: [...args] };
    },
  };
  const result = await executeChecks([check], context);
  const human = renderHuman(result);
  assert.equal(result.ok, false);
  assert.match(human, /mix test --seed [1-9]\d{0,5} exited 2/);
  assert.match(human, /2\) test shared database state \(ExampleTest\)/);
  assert.match(human, /warning: a test helper module is deprecated/);
  assert.match(readFileSync(logPath, "utf8"), /1\) test early failure hidden by later output \(ExampleTest\)/);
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

test("zero executed checks fail closed even when all checks are optional SKIP or BOUNDARY", async () => {
  const allOptionalSkipped = await executeChecks(
    [
      { id: "opt.skip", title: "opt skip", group: "fake", optional: true, run: () => ({ status: "SKIP", detail: "no tool" }) },
      { id: "opt.boundary", title: "opt boundary", group: "fake", optional: true, run: () => ({ status: "BOUNDARY", detail: "wrong os" }) },
    ],
    makeContext(ROOT),
  );
  assert.equal(allOptionalSkipped.ok, false);
  assert.deepEqual(allOptionalSkipped.partial, ["opt.skip", "opt.boundary"]);
  const human = renderHuman({ title: "all-skipped", ...allOptionalSkipped });
  assert.match(human, /no checks executed/);
  assert.match(human, /GATE: FAIL/);
});

test("hygiene.secrets returns SKIP locally when gitleaks is missing and FAIL under CI=true", async () => {
  const secretsCheck = hygieneChecks.find((entry) => entry.id === "hygiene.secrets");
  assert.ok(secretsCheck);
  const makeMissingGitleaksContext = (ci?: string): HarnessContext => ({
    ...makeContext(ROOT, { env: { CI: ci } }),
    run: async (command, args = []) => {
      if (command === "git") {
        return { command, args: [...args], code: 0, signal: null, stdout: ".gitleaks.toml\u0000", stderr: "", timedOut: false, durationMs: 1 };
      }
      throw new MissingToolError("gitleaks");
    },
  });

  const localResult = await secretsCheck.run(makeMissingGitleaksContext(undefined));
  assert.equal(localResult.status, "SKIP");

  const ciResult = await secretsCheck.run(makeMissingGitleaksContext("true"));
  assert.equal(ciResult.status, "FAIL");
  assert.match(ciResult.detail ?? "", /CI=true/);

  const missingConfigDir = tempDirectory();
  const missingConfigResult = await secretsCheck.run(makeContext(missingConfigDir));
  assert.equal(missingConfigResult.status, "FAIL");
  assert.match(missingConfigResult.detail ?? "", /missing \.gitleaks\.toml/);
});

test("hygiene.secrets stages only tracked and non-ignored files for gitleaks", async () => {
  const secretsCheck = hygieneChecks.find((entry) => entry.id === "hygiene.secrets");
  assert.ok(secretsCheck);
  const repo = tempDirectory();
  mkdirSync(path.join(repo, "ignored-dir"), { recursive: true });
  writeFileSync(path.join(repo, ".gitleaks.toml"), 'title = "test"\n[extend]\nuseDefault = true\n');
  writeFileSync(path.join(repo, ".gitignore"), "ignored-dir/\n");
  writeFileSync(path.join(repo, "tracked.txt"), "hello\n");
  writeFileSync(path.join(repo, "untracked.txt"), "world\n");
  writeFileSync(path.join(repo, "ignored-dir", "secret.txt"), "ignored\n");

  let stagedTracked = false;
  let stagedUntracked = false;
  let stagedIgnored = true;
  const ctx: HarnessContext = {
    ...makeContext(repo),
    run: async (command, args = [], options = {}) => {
      if (command === "git") {
        return {
          command, args: [...args], code: 0, signal: null,
          stdout: "tracked.txt\u0000untracked.txt\u0000", stderr: "", timedOut: false, durationMs: 1,
        };
      }
      if (command === "gitleaks") {
        const cwd = options.cwd ?? "";
        stagedTracked = existsSync(path.join(cwd, "tracked.txt"));
        stagedUntracked = existsSync(path.join(cwd, "untracked.txt"));
        stagedIgnored = existsSync(path.join(cwd, "ignored-dir", "secret.txt"));
        return { command, args: [...args], code: 0, signal: null, stdout: "", stderr: "no leaks found", timedOut: false, durationMs: 1 };
      }
      throw new Error(`unexpected command: ${command}`);
    },
  };
  const outcome = await secretsCheck.run(ctx);
  assert.equal(outcome.status, "PASS");
  assert.equal(stagedTracked, true);
  assert.equal(stagedUntracked, true);
  assert.equal(stagedIgnored, false);
});

test("fetchWithTimeout aborts stalled response bodies and runSmokeRelease includes logDir on failure", async () => {
  const server = Bun.serve({
    port: 0,
    fetch() {
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("partial"));
        },
      });
      return new Response(stream, { status: 200, headers: { "content-type": "text/plain" } });
    },
  });
  try {
    const started = Date.now();
    await assert.rejects(fetchWithTimeout(`http://127.0.0.1:${server.port}/stalled`, {}, 150));
    assert.ok(Date.now() - started < 3000, "stalled response body must abort at the timeout");
  } finally {
    await server.stop(true);
  }

  const logDir = tempDirectory();
  const failCtx: HarnessContext = {
    ...makeContext(ROOT),
    run: async (command, args = []) => ({
      command, args: [...args], code: 1, signal: null, stdout: "", stderr: "docker failed", timedOut: false, durationMs: 1,
    }),
  };
  await assert.rejects(
    runSmokeRelease(failCtx, { skipBuild: true, controlImage: "missing:control", logDir }),
    new RegExp(logDir.replaceAll("\\", "\\\\")),
  );
});

test("dockerProblem memoizes docker info once per HarnessContext", async () => {
  let calls = 0;
  const ctx: HarnessContext = {
    ...makeContext(ROOT),
    run: async () => {
      calls += 1;
      return { command: "docker", args: [], code: 0, signal: null, stdout: "28.0.0\n", stderr: "", timedOut: false, durationMs: 1 };
    },
  };
  const results = await Promise.all([dockerProblem(ctx), dockerProblem(ctx), dockerProblem(ctx), dockerProblem(ctx)]);
  assert.deepEqual(results, [null, null, null, null]);
  assert.equal(calls, 1);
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
