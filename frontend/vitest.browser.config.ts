import solid from "@solidjs/vite-plugin";
import tailwindcss from "@tailwindcss/vite";
import { playwright } from "@vitest/browser-playwright";
import type { Page, Request } from "playwright";
import { defineConfig } from "vitest/config";
import type { BrowserCommand } from "vitest/node";

/** Requests and WebSockets the test page attempted since `startRequestLog` (any origin, any type). */
const requestLogs = new WeakMap<Page, string[]>();
const requestEntry = (request: Request): string => `${request.resourceType()} ${request.url()}`;
const startRequestLog: BrowserCommand = ({ page }) => {
  const existing = requestLogs.get(page);
  if (existing !== undefined) {
    existing.length = 0;
    return;
  }
  const requestLog: string[] = [];
  requestLogs.set(page, requestLog);
  page.on("request", (request) => requestLog.push(requestEntry(request)));
  page.on("websocket", (socket) => requestLog.push(`websocket ${socket.url()}`));
};
const readRequestLog: BrowserCommand<[until?: string]> = async ({ page }, until) => {
  const requestLog = requestLogs.get(page);
  if (requestLog === undefined) throw new Error("request log not started");
  if (until !== undefined && !requestLog.includes(until)) {
    await page.waitForRequest((request) => requestEntry(request) === until);
  }
  return requestLog.slice();
};

// Real-browser suites (Chromium via Playwright, dev build of Solid): Step 1A primitive
// behavior, Gate 3 mounted-row reactivity, Gate 5 axe-core and hostile-content checks.
export default defineConfig({
  plugins: [solid(), tailwindcss()],
  optimizeDeps: {
    exclude: ["@ui-sdk/core"],
    // The highlighter worker imports these lazily; warm them before the first browser test so
    // Vite never re-optimizes mid-run (which reloads test iframes and flakes worker tests).
    include: [
      "shiki/core",
      "shiki/engine/javascript",
      "shiki/langs/diff.mjs",
      "shiki/langs/elixir.mjs",
      "shiki/langs/go.mjs",
      "shiki/langs/javascript.mjs",
      "shiki/langs/json.mjs",
      "shiki/langs/shellscript.mjs",
      "shiki/langs/tsx.mjs",
      "shiki/langs/typescript.mjs",
      "shiki/themes/github-dark-default.mjs",
      "shiki/themes/github-light-default.mjs",
    ],
  },
  worker: { format: "es" },
  test: {
    include: ["src/**/*.browser.test.tsx"],
    testTimeout: 30_000,
    // The default 1 s is too tight for a cold highlighter Worker when every file runs at once.
    expect: { poll: { timeout: 10_000 } },
    setupFiles: ["src/test-support/setup.ts", "src/test-support/setup.browser.ts"],
    unstubGlobals: true,
    browser: {
      enabled: true,
      headless: true,
      provider: playwright(),
      instances: [{ browser: "chromium", viewport: { width: 1440, height: 1000 } }],
      commands: { startRequestLog, readRequestLog },
    },
  },
});
