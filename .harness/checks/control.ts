import { randomInt } from "node:crypto";
import path from "node:path";
import { commandCheck } from "../lib/command-check.ts";
import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";
import { MIX_DEPS } from "./shared.ts";

const PRODUCTION_ENV: NodeJS.ProcessEnv = Object.freeze({
  MIX_ENV: "prod",
  ENTRA_TENANT_ID: "11111111-2222-3333-4444-555555555555",
  ENTRA_CLIENT_ID: "11111111-2222-3333-4444-555555555555",
  SECRET_KEY_BASE: "ci-only-secret-key-base-0123456789abcdef",
  SYMMETRY_PUBLIC_ORIGIN: "https://symmetry.example.test",
  SYMMETRY_CLOAK_PRIMARY_KEY_ID: "ci-key-1",
  SYMMETRY_CLOAK_PRIMARY_KEY: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
  DATABASE_URL: "postgresql://symmetry:ci-only-db-credential@db.example.test:5432/symmetry_control",
  PGSSLMODE: "disable",
});
const ZERO_CLOAK_KEY = Buffer.alloc(32).toString("base64");
const RUN_EMPTY = ["run", "--no-start", "-e", ""];

const controlRoot = (context: HarnessContext): string => path.join(context.root, "control");
const productionEnv = (overrides: NodeJS.ProcessEnv = {}): NodeJS.ProcessEnv => ({ ...PRODUCTION_ENV, ...overrides });

const checks: Check[] = [
  commandCheck({ id: "control.deps", title: "mix deps.get", group: "control", steps: [MIX_DEPS] }),
  commandCheck({
    id: "control.compile",
    title: "mix compile --warnings-as-errors; no compile-connected cycles",
    group: "control",
    steps: [
      { label: "control compile", command: "mix", args: ["compile", "--warnings-as-errors"], cwd: "control", timeoutMs: 900000 },
      {
        label: "no compile-connected cycles", command: "mix",
        args: ["xref", "graph", "--format", "cycles", "--label", "compile-connected", "--fail-above", "0"],
        cwd: "control", timeoutMs: 300000,
      },
    ],
  }),
  commandCheck({
    id: "control.db-baseline",
    title: "fresh PostgreSQL 18 baseline",
    group: "control",
    steps: [{
      label: "mix ecto.reset", command: "mix", args: ["ecto.reset", "--quiet"], cwd: "control",
      env: { MIX_ENV: "test" }, timeoutMs: 600000,
    }],
  }),
  commandCheck({
    id: "control.test",
    title: "mix test",
    group: "control",
    steps: [(context) => {
      const outputFile = context.env.SYMMETRY_CONTROL_TEST_LOG;
      return {
        label: "control tests",
        command: "mix",
        // Keep the seed in the command diagnostic even if ExUnit's header falls out of the captured tail.
        args: ["test", "--seed", String(randomInt(1, 1_000_000))],
        cwd: "control", env: { MIX_ENV: "test" }, timeoutMs: 1200000,
        ...(outputFile ? { outputFile } : {}),
      };
    }],
  }),
  commandCheck({
    id: "control.prod-compile",
    title: "production compile --warnings-as-errors",
    group: "control",
    steps: [{
      label: "production compile", command: "mix", args: ["compile", "--warnings-as-errors"], cwd: "control",
      env: productionEnv(), timeoutMs: 900000,
    }],
  }),
  commandCheck({
    id: "control.auth-surface",
    title: "production auth surface has no dev bypass",
    group: "control",
    steps: [{
      label: "production auth surface", command: "mix",
      args: ["run", "--no-start", "../.harness/checks/prod-auth-surface.exs"],
      cwd: "control", env: productionEnv(), timeoutMs: 300000,
    }],
    detail: (_context, last) => last.stdout.trim().split("\n").at(-1) ?? "",
  }),
  {
    id: "control.runtime-guards",
    title: "production runtime refuses dev bypass, blank Entra configuration and example secrets",
    group: "control",
    async run(context) {
      const cwd = controlRoot(context);
      const rejected: Array<[NodeJS.ProcessEnv, string]> = [
        [productionEnv({ SYMMETRY_DEV_AUTH_BYPASS: "0" }), "a production release must reject any SYMMETRY_DEV_AUTH_BYPASS presence"],
        [productionEnv({ ENTRA_TENANT_ID: "   " }), "a production release must reject blank ENTRA_TENANT_ID"],
        [productionEnv({ SECRET_KEY_BASE: "change-me-generate-with-mix-phx-gen-secret" }), "a production release must reject the example SECRET_KEY_BASE"],
        [productionEnv({ SYMMETRY_CLOAK_PRIMARY_KEY: ZERO_CLOAK_KEY }), "a production release must reject the all-zero example Cloak key"],
        [
          productionEnv({ SYMMETRY_CLOAK_RETIRED_KEYS: ZERO_CLOAK_KEY, SYMMETRY_CLOAK_RETIRED_KEY_IDS: "old" }),
          "a production release must reject an all-zero retired Cloak key",
        ],
      ];
      for (const [env, message] of rejected) {
        const result = await context.run("mix", RUN_EMPTY, { cwd, env, timeoutMs: 120000 });
        if (result.code === 0) throw new Error(message);
      }
      assertOk(
        await context.run("mix", RUN_EMPTY, { cwd, env: productionEnv({ ENTRA_REQUIRED_GROUP_ID: "" }), timeoutMs: 120000 }),
        "empty ENTRA_REQUIRED_GROUP_ID",
      );
      return { status: "PASS" };
    },
  },
];

export default checks;
