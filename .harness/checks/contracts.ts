import path from "node:path";
import process from "node:process";
import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

const at = (context: HarnessContext, ...segments: string[]): string => path.join(context.root, ...segments);

// Bun executes every contract script; fall back to the running runtime when bun is not on PATH.
const bun = Bun.which("bun") ?? process.execPath;

const checks: Check[] = [
  {
    id: "contracts.elixir-deps",
    title: "control dependencies for the Elixir parity check",
    group: "contracts",
    async run(context) {
      assertOk(
        await context.run("mix", ["deps.get"], { cwd: path.join(context.root, "control"), timeoutMs: 600000 }),
        "mix deps.get",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "contracts.schema-sync",
    title: "generated schema copies match contracts/v2",
    group: "contracts",
    async run(context) {
      assertOk(
        await context.run(bun, ["run", at(context, "contracts", "scripts", "generate.ts"), "--check"], {
          cwd: context.root,
        }),
        "schema sync",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "contracts.typecheck",
    title: "TypeScript contract types compile",
    group: "contracts",
    async run(context) {
      assertOk(
        await context.run(
          bun,
          ["run", at(context, "node_modules", "typescript", "bin", "tsc"), "--project", at(context, "contracts", "tsconfig.json")],
          { cwd: context.root },
        ),
        "contracts typecheck",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "contracts.tests",
    title: "contract tooling unit tests",
    group: "contracts",
    async run(context) {
      assertOk(
        await context.run(bun, ["test", at(context, "contracts", "scripts", "contracts.test.ts")], {
          cwd: context.root,
        }),
        "contract tooling tests",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "contracts.parity",
    title: "raw scan and Draft 7 parity in Elixir, Go and TypeScript",
    group: "contracts",
    async run(context) {
      assertOk(
        await context.run(bun, ["run", at(context, "contracts", "scripts", "check.ts")], {
          cwd: context.root,
          timeoutMs: 900000,
        }),
        "contract parity",
      );
      return { status: "PASS" };
    },
  },
];

export default checks;
