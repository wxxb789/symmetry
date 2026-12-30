import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { commandCheck, type CommandStep } from "../lib/command-check.ts";
import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";
import { MIX_DEPS } from "./control.ts";
import { GO_ENV } from "./daemon.ts";

// Bun executes every contract script; fall back to the running runtime when bun is not on PATH.
const bun = Bun.which("bun") ?? process.execPath;

const contract = (id: string, title: string, step: CommandStep): Check =>
  commandCheck({ id, title, group: "contracts", steps: [step] });

type ParityRuntime = Omit<CommandStep, "label"> & { runtime: string };

/** The runtime writes its corpus verdicts to `SYMMETRY_CORPUS_VERDICTS`; they must equal Bun's. */
const parity = (id: string, title: string, plan: (context: HarnessContext) => ParityRuntime): Check => ({
  id,
  title,
  group: "contracts",
  async run(context) {
    // Loaded on demand: Ajv is installed only in jobs that ran `pnpm install`.
    const { bunVerdicts, compareVerdicts } = await import("../../contracts/scripts/lib/parity.ts");
    const expected = bunVerdicts();
    const { runtime, command, args, cwd = ".", env, ...options } = plan(context);
    const scratch = mkdtempSync(path.join(tmpdir(), "symmetry-parity-"));
    try {
      const verdicts = path.join(scratch, `${runtime}.json`);
      assertOk(
        await context.run(command, args, {
          ...options,
          cwd: path.join(context.root, cwd),
          env: { ...env, SYMMETRY_CORPUS_VERDICTS: verdicts },
        }),
        `${runtime} contracts`,
      );
      return { status: "PASS", detail: compareVerdicts(runtime, expected, verdicts) };
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  },
});

const checks: Check[] = [
  contract("contracts.elixir-deps", "control dependencies for the Elixir parity check", MIX_DEPS),
  contract("contracts.generate", "TypeSpec protocol artifacts are up to date", {
    label: "protocol generation", command: bun, args: ["run", "./contracts/scripts/generate.ts", "--check"],
  }),
  contract("contracts.typecheck", "TypeScript contract types compile", {
    label: "contracts typecheck", command: bun,
    args: ["run", "./node_modules/typescript/bin/tsc", "--project", "contracts/tsconfig.json"],
  }),
  contract("contracts.tests", "contract tooling unit tests", {
    label: "contract tooling tests", command: bun, args: ["test", "./contracts/scripts/contracts.test.ts"],
  }),
  contract("contracts.protocol-tests", "Draft 2020-12, fixture and valibot parity tests", {
    label: "protocol parity tests", command: bun, args: ["test", "./contracts/scripts/protocol.test.ts"], timeoutMs: 300000,
  }),
  contract("contracts.conformance", "router and Phoenix Channel 1:1 protocol conformance", {
    label: "protocol conformance", command: bun, args: ["run", "./contracts/scripts/conformance.ts"], timeoutMs: 300000,
  }),
  parity("contracts.parity-go", "Draft 2020-12 and raw scan parity in Go", (context) => ({
    runtime: "go",
    command: context.env.SYMMETRY_GO ?? "go",
    args: ["test", "./internal/contracts", "-count=1"],
    cwd: "daemon",
    env: GO_ENV,
    timeoutMs: 600000,
  })),
  parity("contracts.parity-elixir", "raw scan and corpus parity in Elixir", (context) => ({
    runtime: "elixir",
    command: context.env.SYMMETRY_MIX ?? "mix",
    args: ["run", "--no-start", "../contracts/scripts/elixir_check.exs"],
    cwd: "control",
    env: { SYMMETRY_CONTRACTS_DIR: path.join(context.root, "contracts") },
    timeoutMs: 900000,
  })),
];

export default checks;
