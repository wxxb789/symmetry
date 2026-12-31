import assert from "node:assert/strict";
import { test } from "bun:test";
import formalHygiene from "../checks/formal-hygiene.ts";
import formalChecks from "../checks/formal.ts";
import { makeContext } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";
import { ROOT, tempDirs } from "./support.ts";

const tempDir = tempDirs();

test("the formal check fails, never skips, without a toolchain", async () => {
  const { results, ok } = await executeChecks(formalChecks, makeContext(ROOT, { env: { PATH: "" } }));
  assert.equal(ok, false);
  assert.equal(results[0]?.status, "FAIL");
});

test("formal verdict code may mention console streams and regexes in prose but never read them", async () => {
  // One compiler session judges both files.
  const root = tempDir({
    "tsconfig.harness.json": JSON.stringify({ include: [".harness/**/*.ts"] }),
    ".harness/checks/formal.ts": "export {};\n",
    ".harness/lib/formal-prose.ts": 'export const note = "stdout.match(...) is forbidden";\n',
    ".harness/lib/formal-reader.ts": `export function verdict(result: { stdout: string; stderr: string }) {
      const { "stderr": errors } = result;
      return errors || result.stdout.match("green") || /green/ || new RegExp("green");
    }`,
  });
  const violated = (await executeChecks([formalHygiene], makeContext(root))).results[0]!;
  assert.equal(violated.status, "FAIL");
  assert.doesNotMatch(violated.detail, /formal-prose/);
  for (const access of ["stdout", "match", "stderr", "regular expression", "RegExp"]) assert.ok(violated.detail.includes(access), access);
}, 30_000);
