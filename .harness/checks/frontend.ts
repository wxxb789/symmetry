import { commandCheck, type CommandStep } from "../lib/command-check.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

const frontend = ["--filter", "@symmetry/frontend"];

const pnpm = (label: string, script: string, timeoutMs: number): CommandStep => ({
  label, command: "pnpm", args: [...frontend, script], timeoutMs,
});

function installChromium(context: HarnessContext): CommandStep {
  const args = [...frontend, "exec", "playwright", "install"];
  // Linux runners need Playwright's shared-library set; other platforms only fetch the browser.
  if (context.platform === "linux") args.push("--with-deps");
  args.push("chromium");
  return { label: "playwright chromium install", command: "pnpm", args, timeoutMs: 1_800_000 };
}

const checks: Check[] = [
  commandCheck({
    id: "frontend.typecheck",
    title: "Solid 2 typecheck",
    group: "frontend",
    steps: [pnpm("frontend typecheck", "typecheck", 600000)],
  }),
  commandCheck({
    id: "frontend.lint",
    title: "oxlint and eslint",
    group: "frontend",
    steps: [pnpm("frontend lint", "lint", 600000)],
  }),
  commandCheck({
    id: "frontend.test",
    title: "vitest suite",
    group: "frontend",
    steps: [pnpm("frontend tests", "test", 900000)],
  }),
  commandCheck({
    id: "frontend.build",
    title: "vite build and asset staging",
    group: "frontend",
    steps: [pnpm("frontend build", "build", 900000)],
  }),
  commandCheck({
    id: "frontend.browser",
    title: "Playwright Chromium and the vitest browser suite",
    group: "frontend",
    steps: [installChromium, pnpm("frontend browser tests", "test:browser", 1_800_000)],
  }),
  commandCheck({
    id: "storybook.accessibility",
    title: "Storybook accessibility in both themes and Step 1A browser interactions",
    group: "storybook",
    steps: [installChromium, pnpm("storybook accessibility", "test:storybook", 1_800_000)],
  }),
];

export default checks;
