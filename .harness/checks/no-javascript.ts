import { readFileSync } from "node:fs";
import path from "node:path";
import { assertOk } from "../lib/process.ts";
import { isRecord } from "../lib/shape.ts";
import type { Check } from "../lib/types.ts";

export const JAVASCRIPT_SUFFIXES = [".js", ".mjs", ".cjs"] as const;
export const TOOLING_PATHSPECS = [".github", ".harness", "contracts", "e2e", "frontend", "scripts", "package.json"] as const;
/** The gate and its fixtures must contain the forbidden tokens to prove they are rejected. */
export const SELF_EXEMPT: Readonly<Record<string, true>> = {
  ".harness/checks/no-javascript.ts": true,
  ".harness/tests/no-javascript.test.ts": true,
};

const SCANNED_SUFFIXES: Readonly<Record<string, true>> = {
  ".ts": true,
  ".tsx": true,
  ".mts": true,
  ".cts": true,
  ".exs": true,
  ".sh": true,
  ".ps1": true,
};
const WORKFLOW_SUFFIXES: Readonly<Record<string, true>> = { ".yml": true, ".yaml": true };

/**
 * An `npm`/`npx` command token, not a substring of a path, URL, package alias (`npm:`), or identifier.
 * Comments and documentation are scanned too: the CLI name may not appear as a command anywhere in tooling.
 */
const CLI_COMMAND = String.raw`(?<![A-Za-z0-9_/.:@$-])(?:npm|npx)(?![\w/:@.\-])`;
/**
 * A path-qualified `.../npm` or `.../npx` in a known shell command (`scripts`, workflow `run:`).
 * The package-manager token is only a command when it starts a word and ends one.
 */
const PATH_QUALIFIED_CLI = "(?:^|[\\s\"'`;&|(])(?:\\S*/)?(?:npm|npx)(?=\\s|$|[;&|)])";

const isCommandInvocation = (value: string): boolean => new RegExp(CLI_COMMAND).test(value) || new RegExp(PATH_QUALIFIED_CLI).test(value);

export interface Violation {
  file: string;
  line: number;
  command: string;
}

export function findTrackedJavaScript(files: readonly string[]): string[] {
  return files.filter((file) => JAVASCRIPT_SUFFIXES.includes(path.extname(file).toLowerCase() as (typeof JAVASCRIPT_SUFFIXES)[number]));
}

function lineOf(raw: string, needle: string): number {
  const index = raw.indexOf(needle);
  if (index < 0) return 0;
  let line = 1;
  for (let i = 0; i < index; i += 1) if (raw.charCodeAt(i) === 10) line += 1;
  return line;
}

/**
 * The 1-based line inside a YAML block scalar whose parsed value lost its indentation.
 * Anchors on the first matching value line, then offsets the offending line within the value.
 */
function locateCommand(raw: string, value: string): { line: number; command: string } {
  const valueLines = value.split("\n");
  const offset = valueLines.findIndex(isCommandInvocation);
  const anchor = valueLines.find((line) => line.trim().length > 0);
  if (offset >= 0 && anchor !== undefined) {
    const start = raw.split("\n").findIndex((line) => line.trim() === anchor.trim());
    if (start >= 0) return { line: start + offset + 1, command: (valueLines[offset] ?? "").trim() };
  }
  return { line: lineOf(raw, value), command: value };
}

/** Package aliases such as `"typescript": "npm:@typescript/typescript6@6.0.2"` only ever live outside `scripts`. */
export function scanPackageScripts(file: string, raw: string, manifest: unknown): Violation[] {
  if (!isRecord(manifest) || !isRecord(manifest["scripts"])) return [];
  const violations: Violation[] = [];
  for (const [name, value] of Object.entries(manifest["scripts"])) {
    if (typeof value === "string" && isCommandInvocation(value)) {
      violations.push({ file, line: lineOf(raw, value), command: `scripts.${name}: ${value}` });
    }
  }
  return violations;
}

export function scanWorkflowRuns(file: string, raw: string, workflow: unknown): Violation[] {
  const violations: Violation[] = [];
  const walk = (node: unknown): void => {
    if (Array.isArray(node)) {
      for (const entry of node) walk(entry);
      return;
    }
    if (!isRecord(node)) return;
    for (const [key, value] of Object.entries(node)) {
      if (key === "run" && typeof value === "string" && isCommandInvocation(value)) {
        violations.push({ file, ...locateCommand(raw, value) });
      } else walk(value);
    }
  };
  walk(workflow);
  return violations;
}

export function scanToolingSource(file: string, source: string): Violation[] {
  const violations: Violation[] = [];
  const pattern = new RegExp(CLI_COMMAND, "g");
  let line = 1;
  let scanned = 0;
  for (const match of source.matchAll(pattern)) {
    const index = match.index;
    for (let i = scanned; i < index; i += 1) if (source.charCodeAt(i) === 10) line += 1;
    scanned = index;
    violations.push({ file, line, command: match[0] });
  }
  return violations;
}

function splitNul(output: string): string[] {
  return output.split("\u0000").filter((entry) => entry.length > 0);
}

const checks: Check[] = [
  {
    id: "hygiene.no-javascript",
    title: "no tracked .js/.mjs/.cjs files and no npm/npx command tokens in tooling",
    group: "hygiene",
    async run(context) {
      const tracked = assertOk(
        await context.run("git", ["ls-files", "-z", "--", ...JAVASCRIPT_SUFFIXES.map((suffix) => `*${suffix}`)], { cwd: context.root }),
        "git ls-files '*.js' '*.mjs' '*.cjs'",
      );
      const javascript = findTrackedJavaScript(splitNul(tracked.stdout));
      if (javascript.length > 0) {
        throw new Error(`tracked JavaScript files must be strict TypeScript:\n${javascript.join("\n")}`);
      }

      const listed = assertOk(await context.run("git", ["ls-files", "-z", "--", ...TOOLING_PATHSPECS], { cwd: context.root }), "git ls-files tooling");
      const files = splitNul(listed.stdout);
      if (files.length === 0) throw new Error("git ls-files returned no tooling files");
      const staleExemptions = Object.keys(SELF_EXEMPT).filter((file) => !files.includes(file));
      if (staleExemptions.length > 0) {
        throw new Error(`scan exemptions reference untracked files:\n${staleExemptions.join("\n")}`);
      }

      const violations: Violation[] = [];
      let scanned = 0;
      for (const file of files) {
        if (SELF_EXEMPT[file] === true) continue;
        const suffix = path.extname(file).toLowerCase();
        const isManifest = path.basename(file) === "package.json";
        if (!isManifest && SCANNED_SUFFIXES[suffix] !== true && WORKFLOW_SUFFIXES[suffix] !== true) continue;
        const raw = readFileSync(path.join(context.root, file), "utf8");
        scanned += 1;
        if (isManifest) {
          let manifest: unknown;
          try {
            manifest = JSON.parse(raw);
          } catch (error) {
            throw new Error(`${file} is not valid JSON: ${error instanceof Error ? error.message : String(error)}`);
          }
          violations.push(...scanPackageScripts(file, raw, manifest));
        } else if (WORKFLOW_SUFFIXES[suffix] === true) {
          violations.push(...scanWorkflowRuns(file, raw, Bun.YAML.parse(raw)));
        } else {
          violations.push(...scanToolingSource(file, raw));
        }
      }
      if (scanned === 0) throw new Error("no tooling sources scanned");
      if (violations.length > 0) {
        throw new Error(
          `npm/npx CLI invocations are forbidden; invoke bun or pnpm instead:\n${violations
            .map((entry) => `${entry.file}:${String(entry.line)}: ${entry.command}`)
            .join("\n")}`,
        );
      }
      return { status: "PASS", detail: `${String(scanned)} tooling files, 0 npm/npx commands` };
    },
  },
];

export default checks;
