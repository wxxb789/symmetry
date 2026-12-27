import assert from "node:assert/strict";
import { test } from "bun:test";
import daemonChecks from "../checks/daemon.ts";
import { makeContext, runProcess } from "../lib/process.ts";
import { executeChecks, renderHuman } from "../lib/report.ts";

for (const [kind, diagnostic, expected] of [
  ["failing subtest", "--- FAIL: TestParent (0.01s)\n    --- FAIL: TestParent/early_failure (0.01s)", /--- FAIL: TestParent\/early_failure/],
  ["timed-out subtest", Array.from({ length: 25 }, (_, index) => `--- FAIL: TestEarlier${index} (0.01s)\n`).join("") +
    "panic: test timed out after 10m0s\nrunning tests:\n\tTestParent/hung (10m0s)", /TestParent\/hung \(10m0s\)/],
] as const) {
  test(`a ${kind} remains named after its failure falls out of the output tail`, async () => {
    const check = daemonChecks.find((entry) => entry.id === "daemon.test");
    assert.ok(check);
    const result = await executeChecks([check], {
      ...makeContext(process.cwd()),
      run: async (command, args = [], options = {}) => {
        const processResult = await runProcess(process.execPath, ["--eval", `
          console.log(${JSON.stringify(diagnostic)});
          console.log("later output\\n".repeat(600));
          process.exit(1);
        `], { ...options, maxOutputBytes: 4000 });
        return { ...processResult, command, args: [...args] };
      },
    });
    assert.equal(result.ok, false);
    assert.match(renderHuman(result), expected);
  });
}
