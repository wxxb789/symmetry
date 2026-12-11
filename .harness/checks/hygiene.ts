import { readdirSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { assertOk, MissingToolError } from "../lib/process.ts";
import type { Check } from "../lib/types.ts";
import ciParityCheck from "./ci-parity.ts";
import eolCheck from "./eol.ts";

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
  ...ciParityCheck,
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
      const directory = path.join(context.root, ".harness", "tests");
      const files = readdirSync(directory)
        .filter((name) => name.endsWith(".test.ts"))
        .sort()
        .map((name) => path.join(directory, name));
      if (files.length === 0) throw new Error("no harness self-tests found");
      assertOk(await context.run(process.execPath, ["test", ...files], { cwd: context.root, timeoutMs: 600000 }), "harness self-tests");
      return { status: "PASS", detail: `${files.length} test files` };
    },
  },
];

export default checks;
