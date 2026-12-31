import assert from "node:assert/strict";
import { test } from "bun:test";
import { auditLockfiles, scanLockfileContent } from "../checks/lockfile.ts";
import { tempDirs } from "./support.ts";

const tempDir = tempDirs();

test("mirror or internal tarball URLs and SHA-1 integrity fail; the public registry is allowed", () => {
  const clean = "resolution: {integrity: sha512-abc==, tarball: https://registry.npmjs.org/a/-/a-1.tgz}";
  assert.deepEqual(scanLockfileContent("lock", clean), []);
  for (const bad of [
    "https://x.visualstudio.com/_packaging/a",
    "https://pkgs.dev.azure.com/org/_packaging",
    "https://dev.azure.com/org",
    "https://packagefeedproxy.example/a",
    "https://ms-feed.example/a",
    "integrity sha1-2jmj7l5rSw0yVb/vlWAYkK/YBwk=",
    "tarball: https://mirror.corp.example/a-1.tgz",
    "tarball: 'http://registry.npmjs.org/a-1.tgz'",
  ]) {
    const found = scanLockfileContent("lock", `${clean}\r\n${bad}`);
    assert.ok(found.length > 0 && found.every((violation) => violation.line === 2), bad);
  }
});

test("a committed lockfile that is missing is a violation", () => {
  assert.deepEqual(auditLockfiles(tempDir({ "pnpm-lock.yaml": "lockfileVersion: 9" })), {
    checked: 1,
    violations: [{ file: "e2e/bun.lock", line: 0, reason: "committed lockfile missing" }],
  });
  assert.deepEqual(auditLockfiles(tempDir()).violations.map((violation) => violation.file), ["pnpm-lock.yaml", "e2e/bun.lock"]);
});
