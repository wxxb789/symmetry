import { readFileSync } from "node:fs";
import path from "node:path";
import { assertOk } from "../lib/process.ts";
import type { Check } from "../lib/types.ts";

export const MAX_SOURCE_LOC = 1000;

export const SOURCE_EXTENSIONS: Readonly<Record<string, true>> = {
  ".ts": true,
  ".tsx": true,
  ".mts": true,
  ".cts": true,
  ".js": true,
  ".jsx": true,
  ".mjs": true,
  ".cjs": true,
  ".go": true,
  ".ex": true,
  ".exs": true,
  ".tsp": true,
  ".css": true,
  ".html": true,
  ".sh": true,
  ".ps1": true,
  ".py": true,
  ".rs": true,
  ".sql": true,
  ".qnt": true,
};

export const GENERATED_PREFIXES: readonly string[] = [
  "contracts/ts/generated/",
  "contracts/generated/",
  "daemon/internal/contracts/gen/",
  "daemon/internal/contracts/schemas/",
];

const GENERATED_FILENAME_PATTERNS: readonly RegExp[] = [
  /\.generated\.[^/]+$/i,
  /\.gen\.[^/]+$/i,
  /(?:^|\/)(?:pnpm-lock\.yaml|bun\.lock|bun\.lockb|package-lock\.json|yarn\.lock|go\.sum|mix\.lock)$/i,
];

const FIXTURE_SEGMENT = /(?:^|\/)(?:fixtures?|testdata)\//i;

const GUARDED_PATH_PATTERNS: readonly RegExp[] = [
  /^compose[^/]*\.ya?ml$/i,
  /^\.github\/workflows\/[^/]+\.ya?ml$/i,
  /^docker\//i,
  /(?:^|\/)(?:Dockerfile(?:\.[^/]+)?|[^/]+\.Dockerfile)$/i,
];

export interface LocViolation {
  file: string;
  lines: number;
}

export function isGeneratedOrExcludedPath(relativePath: string): boolean {
  const normalized = relativePath.replace(/\\/g, "/");
  for (const prefix of GENERATED_PREFIXES) {
    if (normalized.startsWith(prefix)) return true;
  }
  for (const pattern of GENERATED_FILENAME_PATTERNS) {
    if (pattern.test(normalized)) return true;
  }
  if (FIXTURE_SEGMENT.test(normalized)) return true;
  return false;
}

export function isGuardedSourceFile(relativePath: string): boolean {
  const normalized = relativePath.replace(/\\/g, "/");
  if (isGeneratedOrExcludedPath(normalized)) return false;
  for (const pattern of GUARDED_PATH_PATTERNS) {
    if (pattern.test(normalized)) return true;
  }
  const ext = path.extname(normalized).toLowerCase();
  return Object.hasOwn(SOURCE_EXTENSIONS, ext);
}

export function isBinaryBuffer(buffer: Uint8Array): boolean {
  const limit = Math.min(buffer.length, 8192);
  for (let i = 0; i < limit; i += 1) {
    if (buffer[i] === 0) return true;
  }
  return false;
}

export function countLines(buffer: Uint8Array): number {
  if (buffer.length === 0) return 0;
  let lines = 0;
  for (let i = 0; i < buffer.length; i += 1) {
    if (buffer[i] === 10) lines += 1;
  }
  if (buffer[buffer.length - 1] !== 10) lines += 1;
  return lines;
}

export function auditSourceLoc(
  root: string,
  trackedFiles: readonly string[],
  maxLoc: number = MAX_SOURCE_LOC,
): { checked: number; skipped: number; violations: LocViolation[] } {
  const violations: LocViolation[] = [];
  let checked = 0;
  let skipped = 0;
  for (const relativePath of trackedFiles) {
    if (!isGuardedSourceFile(relativePath)) {
      skipped += 1;
      continue;
    }
    const buffer = readFileSync(path.join(root, relativePath));
    if (isBinaryBuffer(buffer)) {
      skipped += 1;
      continue;
    }
    checked += 1;
    const lines = countLines(buffer);
    if (lines > maxLoc) {
      violations.push({ file: relativePath, lines });
    }
  }
  violations.sort((a, b) => b.lines - a.lines || a.file.localeCompare(b.file));
  return { checked, skipped, violations };
}

const checks: Check[] = [
  {
    id: "hygiene.loc",
    title: `hand-written source files are <= ${String(MAX_SOURCE_LOC)} LOC`,
    group: "hygiene",
    async run(context) {
      const listed = assertOk(
        await context.run("git", ["ls-files", "-z"], { cwd: context.root }),
        "git ls-files -z",
      );
      const files = listed.stdout.split("\u0000").filter((entry) => entry.length > 0);
      if (files.length === 0) throw new Error("git ls-files -z returned 0 tracked files");
      const { checked, skipped, violations } = auditSourceLoc(context.root, files);
      if (checked === 0) throw new Error("no hand-written source files checked");
      if (violations.length > 0) {
        const lines = violations.map(
          (entry) => `${entry.file}: ${String(entry.lines)} LOC (limit ${String(MAX_SOURCE_LOC)})`,
        );
        throw new Error(`hand-written source files exceeding ${String(MAX_SOURCE_LOC)} LOC (${String(violations.length)}):\n${lines.join("\n")}`);
      }
      return {
        status: "PASS",
        detail: `${String(checked)} source files <= ${String(MAX_SOURCE_LOC)} LOC (${String(skipped)} skipped)`,
      };
    },
  },
];

export default checks;
