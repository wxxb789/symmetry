import assert from "node:assert/strict";
import { test } from "bun:test";
import daemonChecks from "../checks/daemon.ts";
import { makeContext, runProcess } from "../lib/process.ts";
import { executeChecks, renderHuman } from "../lib/report.ts";

test("a failed Go test remains named after its failure falls out of the output tail", async () => {
  const check = daemonChecks.find((entry) => entry.id === "daemon.test");
  assert.ok(check);
  const result = await executeChecks([check], {
    ...makeContext(process.cwd()),
    run: async (command, args = [], options = {}) => {
      const processResult = await runProcess(process.execPath, ["--eval", `
        console.log("--- FAIL: TestParent (0.01s)\\n    --- FAIL: TestParent/early_failure (0.01s)");
        console.log("later output\\n".repeat(600));
        process.exit(1);
      `], { ...options, maxOutputBytes: 4000 });
      return { ...processResult, command, args: [...args] };
    },
  });
  assert.equal(result.ok, false);
  assert.match(renderHuman(result), /--- FAIL: TestParent\/early_failure/);
});
