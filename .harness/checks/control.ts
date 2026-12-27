import { randomInt } from "node:crypto";
import path from "node:path";
import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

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
const RUN_EMPTY = ["run", "--no-start", "-e", ""];

const controlRoot = (context: HarnessContext): string => path.join(context.root, "control");
const productionEnv = (overrides: NodeJS.ProcessEnv = {}): NodeJS.ProcessEnv => ({ ...PRODUCTION_ENV, ...overrides });

const checks: Check[] = [
  {
    id: "control.deps",
    title: "mix deps.get",
    group: "control",
    async run(context) {
      assertOk(await context.run("mix", ["deps.get"], { cwd: controlRoot(context), timeoutMs: 600000 }), "mix deps.get");
      return { status: "PASS" };
    },
  },
  {
    id: "control.compile",
    title: "mix compile --warnings-as-errors",
    group: "control",
    async run(context) {
      assertOk(
        await context.run("mix", ["compile", "--warnings-as-errors"], { cwd: controlRoot(context), timeoutMs: 900000 }),
        "control compile",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "control.db-baseline",
    title: "fresh PostgreSQL 18 baseline",
    group: "control",
    async run(context) {
      assertOk(
        await context.run("mix", ["ecto.reset", "--quiet"], {
          cwd: controlRoot(context),
          env: { MIX_ENV: "test" },
          timeoutMs: 600000,
        }),
        "mix ecto.reset",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "control.test",
    title: "mix test",
    group: "control",
    async run(context) {
      const outputFile = context.env.SYMMETRY_CONTROL_TEST_LOG;
      assertOk(
        // Keep the seed in the command diagnostic even if ExUnit's header falls out of the captured tail.
        await context.run("mix", ["test", "--seed", String(randomInt(1, 1_000_000))], {
          cwd: controlRoot(context), env: { MIX_ENV: "test" }, timeoutMs: 1200000,
          ...(outputFile ? { outputFile } : {}),
        }),
        "control tests",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "control.prod-compile",
    title: "production compile --warnings-as-errors",
    group: "control",
    async run(context) {
      assertOk(
        await context.run("mix", ["compile", "--warnings-as-errors"], {
          cwd: controlRoot(context),
          env: productionEnv(),
          timeoutMs: 900000,
        }),
        "production compile",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "control.auth-surface",
    title: "production auth surface has no dev bypass and no api/v1",
    group: "control",
    async run(context) {
      const script = path.join(context.root, ".harness", "checks", "prod-auth-surface.exs");
      const result = assertOk(
        await context.run("mix", ["run", "--no-start", script], {
          cwd: controlRoot(context),
          env: productionEnv(),
          timeoutMs: 300000,
        }),
        "production auth surface",
      );
      return { status: "PASS", detail: result.stdout.trim().split("\n").at(-1) ?? "" };
    },
  },
  {
    id: "control.runtime-guards",
    title: "production runtime refuses dev bypass and blank Entra configuration",
    group: "control",
    async run(context) {
      const cwd = controlRoot(context);
      const rejected: Array<[NodeJS.ProcessEnv, string]> = [
        [productionEnv({ SYMMETRY_DEV_AUTH_BYPASS: "0" }), "a production release must reject any SYMMETRY_DEV_AUTH_BYPASS presence"],
        [productionEnv({ ENTRA_TENANT_ID: "   " }), "a production release must reject blank ENTRA_TENANT_ID"],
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
