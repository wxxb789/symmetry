import assert from "node:assert/strict";
import path from "node:path";
import { test } from "bun:test";
import { commandCheck } from "../lib/command-check.ts";
import { ProcessFailure } from "../lib/process.ts";
import type { RunOptions } from "../lib/types.ts";
import { fakeContext, processResult, ROOT } from "./support.ts";

const base = { id: "x", title: "x", group: "g" };

function recording(codes: number[] = []) {
  const calls: Array<{ command: string; options: RunOptions }> = [];
  const context = fakeContext(async (command, _args, options = {}) => {
    calls.push({ command, options });
    return processResult({ command, code: codes[calls.length - 1] ?? 0, stdout: `${command} out` });
  });
  return { calls, context };
}

test("steps run in order from the root, forwarding their options, and the detail reads the last result", async () => {
  const { calls, context } = recording();
  const check = commandCheck({
    ...base,
    steps: [
      { label: "one", command: "first", args: [], env: { A: "1" }, timeoutMs: 5, outputFile: "log" },
      // Derived at run time, so it can depend on the context.
      (current) => ({ label: "two", command: `second-${current.node}`, args: [], cwd: "sub" }),
    ],
    detail: (_context, last) => last.stdout,
  });
  assert.deepEqual(await check.run(context), { status: "PASS", detail: "second-node out" });
  assert.deepEqual(calls, [
    { command: "first", options: { env: { A: "1" }, timeoutMs: 5, outputFile: "log", cwd: path.join(ROOT, ".") } },
    { command: "second-node", options: { cwd: path.join(ROOT, "sub") } },
  ]);
});

test("the first non-zero exit stops the check with a labelled failure", async () => {
  const { calls, context } = recording([0, 7]);
  const step = (label: string) => ({ label, command: label, args: [] });
  const check = commandCheck({ ...base, steps: [step("a"), step("broken"), step("never")] });
  await assert.rejects(
    async () => check.run(context),
    (error) => error instanceof ProcessFailure && error.message.startsWith("broken: broken exited 7"),
  );
  assert.deepEqual(calls.map((call) => call.command), ["a", "broken"]);
});

test("a check without steps cannot pass", async () => {
  await assert.rejects(async () => commandCheck({ ...base, steps: [] }).run(fakeContext()), /declares no command steps/);
});
