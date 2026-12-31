import assert from "node:assert/strict";
import { test } from "bun:test";
import { auditSourceLoc, isGuardedSourceFile, MAX_SOURCE_LOC } from "../checks/loc.ts";
import { tempDirs } from "./support.ts";

const tempDir = tempDirs();
const lines = (count: number, trailingNewline = true): string => "x\n".repeat(count - 1) + (trailingNewline ? "x\n" : "x");

test("hand-written code, deployment files and models over the limit are violations", () => {
  const guarded = [
    "src/a.ts", "a.go", "lib/a.ex", "spec/a.qnt", "compose.yaml", "compose.production.yml", ".github/workflows/ci.yml",
    "docker/traefik/policy.yaml", "docker/entry", "e2e/daemon.Dockerfile", "Dockerfile.dev",
  ];
  const skipped = [
    "contracts/generated/openapi.json", "contracts/ts/generated/a.ts", "daemon/internal/contracts/gen/a.go", "src/a.generated.ts",
    "src/a.gen.go", "test/fixtures/a.ts", "pkg/testdata/a.go", "pnpm-lock.yaml", "go.sum", "docs/a.md", "data.json",
  ];
  const root = tempDir(Object.fromEntries([...guarded, ...skipped].map((file) => [file, lines(MAX_SOURCE_LOC + 1)])));
  const result = auditSourceLoc(root, [...guarded, ...skipped]);
  assert.deepEqual(result.violations.map((violation) => violation.file).sort(), [...guarded].sort());
  assert.deepEqual([result.checked, result.skipped], [guarded.length, skipped.length]);
  // Windows paths are normalized before classification.
  assert.deepEqual([isGuardedSourceFile("src\\a.ts"), isGuardedSourceFile("contracts\\generated\\a.ts")], [true, false]);
});

test("the limit counts a last line without a newline, and binary files are skipped", () => {
  const root = tempDir({
    "at-limit.ts": lines(MAX_SOURCE_LOC),
    "over.ts": lines(MAX_SOURCE_LOC + 1, false),
    "binary.ts": `\u0000${lines(MAX_SOURCE_LOC + 1)}`,
  });
  assert.deepEqual(auditSourceLoc(root, ["at-limit.ts", "over.ts", "binary.ts"]), {
    checked: 2,
    skipped: 1,
    violations: [{ file: "over.ts", lines: MAX_SOURCE_LOC + 1 }],
  });
});
