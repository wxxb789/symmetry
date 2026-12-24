import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import formalChecks from "../checks/formal.ts";
import formalHygiene from "../checks/formal-hygiene.ts";
import { makeContext } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

test("the required formal check fails without a usable toolchain", async () => {
  const result = await executeChecks(formalChecks, makeContext(ROOT, { env: { PATH: "" } }));
  assert.equal(result.ok, false);
  assert.deepEqual(result.results.map((check) => check.status), ["FAIL"]);
});

test("formal hygiene rejects console and regex accesses in a seeded verdict, not matching prose", async () => {
  const root = mkdtempSync(path.join(tmpdir(), "symmetry-formal-hygiene-"));
  try {
    const lib = path.join(root, ".harness", "lib");
    const checks = path.join(root, ".harness", "checks");
    mkdirSync(lib, { recursive: true });
    mkdirSync(checks, { recursive: true });
    writeFileSync(path.join(root, "tsconfig.harness.json"), JSON.stringify({ include: [".harness/**/*.ts"] }));
    writeFileSync(path.join(checks, "formal.ts"), "export {};\n");
    const file = path.join(lib, "formal-seed.ts");
    writeFileSync(file, 'export const note = "stdout.match(...) is forbidden";\n');
    const context = makeContext(root);
    assert.equal((await executeChecks([formalHygiene], context)).ok, true);

    writeFileSync(file, `export function verdict(result: { stdout: string; stderr: string }) {
      return result.stdout.match("fake green") || new RegExp("green").test(result["stderr"]);
    }`);
    assert.equal((await executeChecks([formalHygiene], context)).ok, false);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
