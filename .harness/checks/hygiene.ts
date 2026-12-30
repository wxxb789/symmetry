import { copyFileSync, existsSync, linkSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { verifyWorkflowSet } from "../lib/ci-parity.ts";
import { commandCheck } from "../lib/command-check.ts";
import { assertOk } from "../lib/process.ts";
import type { Check } from "../lib/types.ts";
import eolCheck from "./eol.ts";
import formalHygiene from "./formal-hygiene.ts";
import locCheck from "./loc.ts";
import lockfileCheck from "./lockfile.ts";
import noJavaScriptChecks from "./no-javascript.ts";

const checks: Check[] = [
  {
    id: "hygiene.gofmt",
    title: "gofmt reports no unformatted Go files",
    group: "hygiene",
    async run(context) {
      const trees = ["daemon", path.join("docker", "solo", "supervisor")];
      const unformatted: string[] = [];
      for (const tree of trees) {
        const result = assertOk(await context.run("gofmt", ["-l", "."], { cwd: path.join(context.root, tree) }), "gofmt -l");
        for (const line of result.stdout.split("\n")) {
          const file = line.trim();
          if (file.length > 0) unformatted.push(path.join(tree, file));
        }
      }
      if (unformatted.length > 0) throw new Error(`gofmt reports unformatted files:\n${unformatted.join("\n")}`);
      return { status: "PASS", detail: `${trees.length} Go trees` };
    },
  },
  ...eolCheck,
  ...locCheck,
  ...lockfileCheck,
  ...noJavaScriptChecks,
  formalHygiene,
  {
    id: "hygiene.ci-parity",
    title: "ci.yml and formal.yml own exact harness groups with SHA-pinned actions and no continue-on-error",
    group: "hygiene",
    run(context) {
      const workflowsDir = path.join(context.root, ".github", "workflows");
      const workflows: Record<string, unknown> = {};
      const findings: string[] = [];
      for (const name of readdirSync(workflowsDir).sort()) {
        if (!/\.ya?ml$/i.test(name)) continue;
        try {
          workflows[name] = Bun.YAML.parse(readFileSync(path.join(workflowsDir, name), "utf8"));
        } catch (error) {
          findings.push(`${name} is not valid YAML: ${error instanceof Error ? error.message : String(error)}`);
        }
      }
      findings.push(...verifyWorkflowSet(workflows, { groups: context.groups }));
      if (findings.length > 0) throw new Error(findings.join("\n"));
      return {
        status: "PASS",
        detail: `${Object.keys(context.groups).length} groups across ${Object.keys(workflows).length} workflows`,
      };
    },
  },
  {
    id: "hygiene.secrets",
    title: "gitleaks reports no committed secrets",
    group: "hygiene",
    optional: "local",
    async run(context) {
      const config = path.join(context.root, ".gitleaks.toml");
      if (!existsSync(config)) {
        return { status: "FAIL", detail: "missing .gitleaks.toml configuration" };
      }
      const listed = assertOk(
        await context.run("git", ["ls-files", "-z", "--cached", "--others", "--exclude-standard"], { cwd: context.root }),
        "git ls-files",
      );
      const files = listed.stdout.split("\u0000").filter((entry) => entry.length > 0);
      if (files.length === 0) {
        return { status: "FAIL", detail: "git ls-files returned 0 files for gitleaks scan" };
      }
      const stageDir = mkdtempSync(path.join(tmpdir(), "symmetry-gitleaks-"));
      const createdDirs = new Set<string>([stageDir]);
      let result;
      try {
        for (const rel of files) {
          const src = path.join(context.root, rel);
          let stat;
          try {
            stat = lstatSync(src);
          } catch {
            continue;
          }
          if (!stat.isFile()) continue;
          const dst = path.join(stageDir, rel);
          const parent = path.dirname(dst);
          if (!createdDirs.has(parent)) {
            mkdirSync(parent, { recursive: true });
            createdDirs.add(parent);
          }
          try {
            linkSync(src, dst);
          } catch {
            copyFileSync(src, dst);
          }
        }
        result = await context.run("gitleaks", ["dir", ".", "--no-banner", "--redact", "--config", config], {
          cwd: stageDir,
          timeoutMs: 300000,
        });
      } finally {
        try { rmSync(stageDir, { recursive: true, force: true }); } catch { /* best-effort */ }
      }
      if (result.code !== 0) {
        const detail = result.stderr.trim() || result.stdout.trim();
        return { status: "FAIL", detail: detail || `gitleaks exited ${result.code}` };
      }
      return { status: "PASS", detail: "no leaks found" };
    },
  },
  commandCheck({
    id: "hygiene.typecheck",
    title: "harness TypeScript typecheck",
    group: "hygiene",
    steps: [(context) => ({
      label: "harness typecheck",
      command: context.node,
      args: ["./node_modules/typescript/bin/tsc", "--noEmit", "-p", "tsconfig.harness.json"],
      timeoutMs: 300000,
    })],
  }),
  commandCheck({
    id: "hygiene.self-tests",
    title: "harness self-tests",
    group: "hygiene",
    steps: [{ label: "harness self-tests", command: process.execPath, args: ["test", "./.harness/tests"], timeoutMs: 600000 }],
    detail: "bun test ./.harness/tests",
  }),
];

export default checks;
