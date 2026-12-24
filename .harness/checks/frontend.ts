import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

const frontend = ["--filter", "@symmetry/frontend"];

async function installChromium(context: HarnessContext): Promise<void> {
  const args = [...frontend, "exec", "playwright", "install"];
  // Linux runners need Playwright's shared-library set; other platforms only fetch the browser.
  if (context.platform === "linux") args.push("--with-deps");
  args.push("chromium");
  assertOk(await context.run("pnpm", args, { cwd: context.root, timeoutMs: 1_800_000 }), "playwright chromium install");
}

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
  {
    id: "frontend.browser",
    title: "Playwright Chromium and the vitest browser suite",
    group: "frontend",
    async run(context) {
      await installChromium(context);
      assertOk(
        await context.run("pnpm", [...frontend, "test:browser"], { cwd: context.root, timeoutMs: 1_800_000 }),
        "frontend browser tests",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "storybook.accessibility",
    title: "Storybook accessibility in both themes and Step 1A browser interactions",
    group: "storybook",
    async run(context) {
      await installChromium(context);
      assertOk(
        await context.run("pnpm", [...frontend, "test:storybook"], { cwd: context.root, timeoutMs: 1_800_000 }),
        "storybook accessibility",
      );
      return { status: "PASS" };
    },
  },
];

export default checks;
