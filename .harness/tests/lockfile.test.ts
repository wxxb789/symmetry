import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, test } from "bun:test";
import lockfileChecks, { auditLockfiles, scanLockfileContent } from "../checks/lockfile.ts";
import { makeContext } from "../lib/process.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const tempDirs: string[] = [];

afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop();
    if (dir) rmSync(dir, { recursive: true, force: true });
  }
});

test("committed repository lockfiles pass lockfile hygiene", async () => {
  const check = lockfileChecks[0];
  assert.ok(check);
  const result = await check.run(makeContext(ROOT));
  assert.equal(result.status, "PASS");
  assert.match(result.detail ?? "", /2 lockfiles clean/);
});

test("scanLockfileContent rejects corporate mirror URLs, internal tarballs, and sha1 hashes", () => {
  const bad = [
    "packages:",
    "  'a@1.0.0':",
    "    resolution: {integrity: sha1-tbcaJaTRavokglkt36YvzMYLx9E=}",
    "  'b@1.0.0':",
    "    resolution: {integrity: sha512-abc==, tarball: https://ms-feed.pkgs.visualstudio.com/pkg.tgz}",
    "  'c@1.0.0':",
    "    resolution: {integrity: sha512-abc==, tarball: https://pkgs.dev.azure.com/org/_packaging/npm/c.tgz}",
    "  'd@1.0.0':",
    "    resolution: {integrity: sha512-abc==, tarball: https://packagefeedproxy.microsoft.io/npm/d.tgz}",
    "  'e@1.0.0':",
    "    resolution: {integrity: sha512-abc==, tarball: https://registry.npmjs.org/e/-/e-1.0.0.tgz}",
    "  'f@1.0.0':",
    "    resolution: {integrity: sha512-abc==, tarball: https://ms-feed.example.internal/npm/f.tgz}",
  ].join("\n");
  const violations = scanLockfileContent("pnpm-lock.yaml", bad);
  assert.ok(violations.some((v) => v.line === 3 && v.reason.includes("SHA-1")));
  assert.ok(violations.some((v) => v.line === 5 && v.reason.includes("visualstudio.com")));
  assert.ok(violations.some((v) => v.line === 5 && v.reason.includes("ms-feed")));
  assert.ok(violations.some((v) => v.line === 7 && v.reason.includes("pkgs.dev.azure.com")));
  assert.ok(violations.some((v) => v.line === 9 && v.reason.includes("packagefeedproxy")));
  assert.ok(!violations.some((v) => v.line === 11), "public registry.npmjs.org tarball must be allowed");
  assert.ok(violations.some((v) => v.line === 13 && v.reason.includes("ms-feed")));
});

test("auditLockfiles fails when a required lockfile is missing or poisoned", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "symmetry-lockfile-"));
  tempDirs.push(dir);
  mkdirSync(path.join(dir, "e2e"), { recursive: true });
  writeFileSync(path.join(dir, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n");
  const missing = auditLockfiles(dir);
  assert.ok(missing.violations.some((v) => v.file === "e2e/bun.lock" && v.reason.includes("missing")));

  writeFileSync(path.join(dir, "e2e/bun.lock"), '{"packages": {"a": ["a@1.0.0", "", {}, "sha1-abc="]}}\n');
  const poisoned = auditLockfiles(dir);
  assert.ok(poisoned.violations.some((v) => v.file === "e2e/bun.lock" && v.reason.includes("SHA-1")));
});
