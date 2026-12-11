import { readdirSync } from "node:fs";
import path from "node:path";
import { assertOk, MissingToolError } from "../lib/process.mjs";
import eolCheck from "./eol.mjs";
import ciParityCheck from "./ci-parity.mjs";

export default [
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
    id: "hygiene.self-tests",
    title: "harness self-tests",
    group: "hygiene",
    async run(context) {
      const directory = path.join(context.root, ".harness", "tests");
      const files = readdirSync(directory)
        .filter((name) => name.endsWith(".test.mjs"))
        .sort()
        .map((name) => path.join(directory, name));
      if (files.length === 0) throw new Error("no harness self-tests found");
      assertOk(await context.run(context.node, ["--test", ...files], { cwd: context.root, timeoutMs: 600000 }), "harness self-tests");
      return { status: "PASS", detail: `${files.length} test files` };
    },
  },
];
