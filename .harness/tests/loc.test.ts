import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, test } from "bun:test";
import locChecks, {
  auditSourceLoc,
  countLines,
  isGuardedSourceFile,
  MAX_SOURCE_LOC,
} from "../checks/loc.ts";
import { makeContext, runProcess } from "../lib/process.ts";
import type { ProcessResult } from "../lib/types.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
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

function tempRepository(): string {
  const dir = mkdtempSync(path.join(tmpdir(), "symmetry-loc-"));
  tempDirs.push(dir);
  return dir;
}

async function git(directory: string, args: readonly string[]): Promise<ProcessResult> {
  const result = await runProcess("git", args, { cwd: directory });
  assert.equal(result.code, 0, `git ${args.join(" ")}: ${result.stderr}`);
  return result;
}

async function repositoryWith(files: Record<string, string | Uint8Array>): Promise<string> {
  const directory = tempRepository();
  await git(directory, ["init", "-q"]);
  await git(directory, ["config", "core.autocrlf", "false"]);
  for (const [relativePath, content] of Object.entries(files)) {
    const fullPath = path.join(directory, relativePath);
    mkdirSync(path.dirname(fullPath), { recursive: true });
    writeFileSync(fullPath, content);
  }
  if (Object.keys(files).length > 0) await git(directory, ["add", "."]);
  return directory;
}

function linesOf(count: number): string {
  return `${Array.from({ length: count }, (_, idx) => `// line ${String(idx + 1)}`).join("\n")}\n`;
}

test("repository hand-written source files pass the LOC guard", async () => {
  const check = locChecks[0];
  assert.ok(check);
  const result = await check.run(makeContext(ROOT));
  assert.equal(result.status, "PASS");
  assert.match(result.detail ?? "", /source files <= 1000 LOC/);
});

test("must-fail: hand-written source file > 1,000 LOC fails while generated file > 1,000 LOC is skipped", async () => {
  const check = locChecks[0];
  assert.ok(check);

  const generatedOnly = await repositoryWith({
    "src/small.ts": linesOf(MAX_SOURCE_LOC),
    "contracts/ts/generated/openapi.d.ts": linesOf(MAX_SOURCE_LOC + 500),
    "daemon/internal/contracts/gen/types.gen.go": linesOf(MAX_SOURCE_LOC + 500),
    "src/api.generated.ts": linesOf(MAX_SOURCE_LOC + 200),
  });
  const passResult = await check.run(makeContext(generatedOnly));
  assert.equal(passResult.status, "PASS");
  assert.match(passResult.detail ?? "", /^1 source files <= 1000 LOC \(3 skipped\)$/);

  const oversized = await repositoryWith({
    "src/too-big.ts": linesOf(MAX_SOURCE_LOC + 1),
    "contracts/ts/generated/openapi.d.ts": linesOf(MAX_SOURCE_LOC + 500),
  });
  await assert.rejects(
    async () => { await check.run(makeContext(oversized)); },
    /src\/too-big\.ts: 1001 LOC \(limit 1000\)/,
  );
}, 15000);

test("auditSourceLoc skips binary files, lockfiles, fixtures, and non-source data", () => {
  const dir = tempRepository();
  const files: Record<string, string | Uint8Array> = {
    "src/ok.go": linesOf(50),
    "daemon/internal/foo/testdata/huge.go": linesOf(MAX_SOURCE_LOC + 50),
    "frontend/fixtures/huge.ts": linesOf(MAX_SOURCE_LOC + 50),
    "pnpm-lock.yaml": linesOf(MAX_SOURCE_LOC + 50),
    "docs/long.md": linesOf(MAX_SOURCE_LOC + 50),
    "src/binary.ts": new Uint8Array([0, 1, 2, 10, 10]),
  };
  for (const [relativePath, content] of Object.entries(files)) {
    const fullPath = path.join(dir, relativePath);
    mkdirSync(path.dirname(fullPath), { recursive: true });
    writeFileSync(fullPath, content);
  }
  const result = auditSourceLoc(dir, Object.keys(files));
  assert.equal(result.checked, 1);
  assert.equal(result.skipped, 5);
  assert.deepEqual(result.violations, []);
});

test("countLines and isGuardedSourceFile handle boundary cases", () => {
  assert.equal(countLines(new Uint8Array()), 0);
  assert.equal(countLines(Buffer.from("a\nb\n")), 2);
  assert.equal(countLines(Buffer.from("a\nb")), 2);
  assert.equal(isGuardedSourceFile("contracts/ts/generated/openapi.d.ts"), false);
  assert.equal(isGuardedSourceFile("daemon/internal/contracts/gen/types.gen.go"), false);
  assert.equal(isGuardedSourceFile("frontend/src/api.generated.ts"), false);
  assert.equal(isGuardedSourceFile("frontend/src/app.ts"), true);
  assert.equal(isGuardedSourceFile("control/lib/app.ex"), true);
  assert.equal(isGuardedSourceFile("daemon/cmd/symmetryd/main.go"), true);
  assert.equal(isGuardedSourceFile("compose.production.yaml"), true);
  assert.equal(isGuardedSourceFile("compose.yml"), true);
  assert.equal(isGuardedSourceFile(".github/workflows/ci.yml"), true);
  assert.equal(isGuardedSourceFile("docker/control.Dockerfile"), true);
  assert.equal(isGuardedSourceFile("e2e/daemon.Dockerfile"), true);
  assert.equal(isGuardedSourceFile("Dockerfile"), true);
  assert.equal(isGuardedSourceFile("docker/traefik/dynamic/policy.yaml"), true);
  assert.equal(isGuardedSourceFile("specs/quint/run_fence.qnt"), true);
  assert.equal(isGuardedSourceFile("specs/quint/fixtures/ignored.qnt"), false);
});

test("must-fail: a hand-written .qnt file over 1,000 LOC fails the LOC guard", async () => {
  const check = locChecks[0];
  assert.ok(check);
  const oversized = await repositoryWith({
    "specs/quint/too-big.qnt": linesOf(MAX_SOURCE_LOC + 1),
    "specs/quint/ok.qnt": linesOf(MAX_SOURCE_LOC),
  });
  await assert.rejects(
    async () => { await check.run(makeContext(oversized)); },
    /specs\/quint\/too-big\.qnt: 1001 LOC \(limit 1000\)/,
  );
});

test("must-fail: maintained Compose, CI, and Docker files > 1,000 LOC fail the guard", async () => {
  const check = locChecks[0];
  assert.ok(check);

  const oversized = await repositoryWith({
    "compose.production.yaml": linesOf(MAX_SOURCE_LOC + 1),
    ".github/workflows/ci.yml": linesOf(MAX_SOURCE_LOC + 2),
    "docker/control.Dockerfile": linesOf(MAX_SOURCE_LOC + 3),
  });
  await assert.rejects(
    async () => { await check.run(makeContext(oversized)); },
    (error: unknown) => {
      assert.ok(error instanceof Error);
      assert.match(error.message, /compose\.production\.yaml: 1001 LOC \(limit 1000\)/);
      assert.match(error.message, /\.github\/workflows\/ci\.yml: 1002 LOC \(limit 1000\)/);
      assert.match(error.message, /docker\/control\.Dockerfile: 1003 LOC \(limit 1000\)/);
      return true;
    },
  );
}, 15000);
