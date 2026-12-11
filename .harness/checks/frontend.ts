import { assertOk } from "../lib/process.ts";
import type { Check } from "../lib/types.ts";

const frontend = ["--filter", "@symmetry/frontend"];

const checks: Check[] = [
  {
    id: "frontend.typecheck",
    title: "Solid 2 typecheck",
    group: "frontend",
    async run(context) {
      assertOk(await context.run("pnpm", [...frontend, "typecheck"], { cwd: context.root, timeoutMs: 600000 }), "frontend typecheck");
      return { status: "PASS" };
    },
  },
  {
    id: "frontend.lint",
    title: "oxlint and eslint",
    group: "frontend",
    async run(context) {
      assertOk(await context.run("pnpm", [...frontend, "lint"], { cwd: context.root, timeoutMs: 600000 }), "frontend lint");
      return { status: "PASS" };
    },
  },
  {
    id: "frontend.test",
    title: "vitest suite",
    group: "frontend",
    async run(context) {
      assertOk(await context.run("pnpm", [...frontend, "test"], { cwd: context.root, timeoutMs: 900000 }), "frontend tests");
      return { status: "PASS" };
    },
  },
  {
    id: "frontend.build",
    title: "vite build and asset staging",
    group: "frontend",
    async run(context) {
      assertOk(await context.run("pnpm", [...frontend, "build"], { cwd: context.root, timeoutMs: 900000 }), "frontend build");
      return { status: "PASS" };
    },
  },
];

export default checks;
