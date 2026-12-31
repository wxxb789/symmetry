import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import controlChecks from "../checks/control.ts";
import daemonChecks from "../checks/daemon.ts";
import { runProcess, TimeoutError } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";
import { fakeContext, processResult, ROOT, tempDirs } from "./support.ts";

const tempDir = tempDirs();
/** More than the 1 MiB a result keeps, so anything printed before it is gone from the tail. */
const FILLER = `${"x".repeat(1024)}\n`.repeat(1100);

test("a failing Control test reports its seed and output tail and keeps the full ExUnit log", async () => {
  const directory = tempDir();
  const log = path.join(directory, "mix-test.log");
  const script = "console.log('ExUnit failure 1'); console.error('warning: unused'); process.exit(2)";
  // The real runner, with `mix` replaced by a script, so tail capture and outputFile are genuine.
  const context = fakeContext(
    (_command, args = [], options = {}) => runProcess(process.execPath, ["-e", script, ...args], { ...options, cwd: directory }),
    { env: { SYMMETRY_CONTROL_TEST_LOG: log } },
  );
  const { results } = await executeChecks(controlChecks.filter((check) => check.id === "control.test"), context);
  assert.equal(results[0]?.status, "FAIL");
  assert.match(results[0]?.detail ?? "", /test --seed \d+ exited 2\nExUnit failure 1\nwarning: unused/);
  assert.equal(readFileSync(log, "utf8").trim(), "ExUnit failure 1");
});

test("failed and timed-out Go tests stay named after their lines leave the output tail", async () => {
  const cases = [
    {
      output: "--- FAIL: TestLease (0.00s)\n    --- FAIL: TestLease/expired (0.00s)\n",
      names: ["--- FAIL: TestLease (0.00s)", "--- FAIL: TestLease/expired (0.00s)"],
      timedOut: false,
    },
    {
      output: "panic: test timed out after 1m\nrunning tests:\n\tTestHang (59s)\n",
      names: ["panic: test timed out after 1m", "TestHang (59s)"],
      timedOut: true,
    },
  ];
  const daemonTest = daemonChecks.filter((check) => check.id === "daemon.test");
  for (const { output, names, timedOut } of cases) {
    const context = fakeContext(async (command, args = [], options = {}) => {
      assert.ok(options.outputFile);
      writeFileSync(options.outputFile, output + FILLER);
      const failed = processResult({ command, args: [...args], code: timedOut ? null : 1, timedOut, stdout: FILLER.slice(-100) });
      if (timedOut) throw new TimeoutError(failed, 60_000);
      return failed;
    }, { root: ROOT });
    const { results } = await executeChecks(daemonTest, context);
    assert.equal(results[0]?.status, "FAIL");
    for (const name of names) assert.ok(results[0]?.detail.includes(name), `${name} missing from the diagnostic`);
  }
});
