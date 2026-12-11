import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { verifyCiParity, verifyWorkflowActionPins } from "../lib/ci-parity.ts";
import { assertOk, MissingToolError } from "../lib/process.ts";
import type { Check } from "../lib/types.ts";
import eolCheck from "./eol.ts";
import lockfileCheck from "./lockfile.ts";

const checks: Check[] = [
  {
    id: "hygiene.gofmt",
    title: "gofmt reports no unformatted Go files",
    group: "hygiene",
    async run(context) {
      let result;
      try {
        result = await context.run("gofmt", ["-l", "."], { cwd: path.join(context.root, "daemon") });
      } catch (error) {
        if (error instanceof MissingToolError) return { status: "SKIP", detail: "gofmt not installed" };
        throw error;
      }
      assertOk(result, "gofmt -l");
      const files = result.stdout.split("\n").filter((line) => line.trim().length > 0);
      if (files.length > 0) throw new Error(`gofmt reports unformatted files:\n${files.join("\n")}`);
      return { status: "PASS" };
    },
  },
  ...eolCheck,
  ...lockfileCheck,
  {
    id: "hygiene.ci-parity",
    title: "every ci.yml job calls exactly one harness group and all workflow actions are SHA-pinned",
    group: "hygiene",
    run(context) {
      const workflowsDir = path.join(context.root, ".github", "workflows");
      const ciFile = path.join(workflowsDir, "ci.yml");
      const findings = verifyCiParity(readFileSync(ciFile, "utf8"), { groups: context.groups });
      for (const name of readdirSync(workflowsDir).sort()) {
        if (!/\.ya?ml$/i.test(name) || name === "ci.yml") continue;
        const parsed = Bun.YAML.parse(readFileSync(path.join(workflowsDir, name), "utf8"));
        findings.push(...verifyWorkflowActionPins(name, parsed));
      }
      if (findings.length > 0) throw new Error(findings.join("\n"));
      return { status: "PASS", detail: `${Object.keys(context.groups).length} jobs` };
    },
  },
  {
    id: "hygiene.secrets",
    title: "gitleaks reports no committed secrets",
    group: "hygiene",
    optional: true,
    async run(context) {
      const config = path.join(context.root, ".gitleaks.toml");
      const args = ["dir", ".", "--no-banner", "--redact"];
      if (existsSync(config)) args.push("--config", ".gitleaks.toml");
      let result;
      try {
        result = await context.run("gitleaks", args, { cwd: context.root, timeoutMs: 300000 });
      } catch (error) {
        if (error instanceof MissingToolError) {
          if (context.env.CI === "true" || context.env.CI === "1") {
            return { status: "FAIL", detail: "gitleaks is required under CI=true" };
          }
          return { status: "SKIP", detail: "gitleaks not installed" };
        }
        throw error;
      }
      if (result.code !== 0) {
        const detail = result.stderr.trim() || result.stdout.trim();
        return { status: "FAIL", detail: detail || `gitleaks exited ${result.code}` };
      }
      return { status: "PASS", detail: "no leaks found" };
    },
  },
  {
    id: "hygiene.typecheck",
    title: "harness TypeScript typecheck",
    group: "hygiene",
    async run(context) {
      const tsc = path.join(context.root, "node_modules", "typescript", "bin", "tsc");
      assertOk(
        await context.run(context.node, [tsc, "--noEmit", "-p", path.join(context.root, "tsconfig.harness.json")], {
          cwd: context.root,
          timeoutMs: 300000,
        }),
        "harness typecheck",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "hygiene.self-tests",
    title: "harness self-tests",
    group: "hygiene",
    async run(context) {
      assertOk(await context.run(process.execPath, ["test", "./.harness/tests"], { cwd: context.root, timeoutMs: 600000 }), "harness self-tests");
      return { status: "PASS", detail: "bun test ./.harness/tests" };
    },
  },
];

export default checks;
