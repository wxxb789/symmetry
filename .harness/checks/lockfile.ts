import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import type { Check } from "../lib/types.ts";

export const LOCKFILE_PATHS = ["pnpm-lock.yaml", "e2e/bun.lock"] as const;

const FORBIDDEN_PATTERNS: ReadonlyArray<{ label: string; regex: RegExp }> = [
  { label: "corporate mirror URL (visualstudio.com)", regex: /visualstudio\.com/i },
  { label: "corporate mirror URL (pkgs.dev.azure.com)", regex: /pkgs\.dev\.azure\.com/i },
  { label: "corporate mirror URL (dev.azure.com)", regex: /dev\.azure\.com/i },
  { label: "corporate mirror URL (packagefeedproxy)", regex: /packagefeedproxy/i },
  { label: "corporate mirror URL (ms-feed)", regex: /ms-feed/i },
  { label: "SHA-1 integrity entry", regex: /\bsha1-[A-Za-z0-9+/]+=*/ },
];

const TARBALL_LINE = /\btarball:\s*([^\s,}]+)/;
const PUBLIC_NPM_TARBALL = /^['"]?https:\/\/registry\.npmjs\.org\//i;

export interface LockfileViolation {
  file: string;
  line: number;
  reason: string;
}

export function scanLockfileContent(file: string, content: string): LockfileViolation[] {
  const violations: LockfileViolation[] = [];
  const lines = content.split(/\r?\n/);
  for (let index = 0; index < lines.length; index += 1) {
    const line = lines[index] ?? "";
    for (const rule of FORBIDDEN_PATTERNS) {
      if (rule.regex.test(line)) {
        violations.push({ file, line: index + 1, reason: rule.label });
      }
    }
    const tarball = TARBALL_LINE.exec(line);
    if (tarball?.[1] && !PUBLIC_NPM_TARBALL.test(tarball[1])) {
      violations.push({ file, line: index + 1, reason: `non-npmjs tarball URL (${tarball[1]})` });
    }
  }
  return violations;
}

export function auditLockfiles(root: string, files: readonly string[] = LOCKFILE_PATHS): {
  checked: number;
  violations: LockfileViolation[];
} {
  const violations: LockfileViolation[] = [];
  let checked = 0;
  for (const relativePath of files) {
    const fullPath = path.join(root, relativePath);
    if (!existsSync(fullPath)) {
      violations.push({ file: relativePath, line: 0, reason: "committed lockfile missing" });
      continue;
    }
    checked += 1;
    violations.push(...scanLockfileContent(relativePath, readFileSync(fullPath, "utf8")));
  }
  return { checked, violations };
}

const checks: Check[] = [
  {
    id: "hygiene.lockfile",
    title: "committed JS/TS lockfiles contain no corporate mirrors or SHA-1 hashes",
    group: "hygiene",
    run(context) {
      const { checked, violations } = auditLockfiles(context.root);
      if (checked === 0) throw new Error("no lockfiles checked");
      if (violations.length > 0) {
        const lines = violations.map((entry) =>
          entry.line > 0 ? `${entry.file}:${entry.line}: ${entry.reason}` : `${entry.file}: ${entry.reason}`,
        );
        throw new Error(`lockfile hygiene violations (${violations.length}):\n${lines.join("\n")}`);
      }
      return { status: "PASS", detail: `${checked} lockfiles clean` };
    },
  },
];

export default checks;
