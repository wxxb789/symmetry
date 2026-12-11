import solid from "@solidjs/vite-plugin";
import tailwindcss from "@tailwindcss/vite";
import { playwright } from "@vitest/browser-playwright";
import type { Page } from "playwright";
import { defineConfig } from "vitest/config";
import type { BrowserCommand } from "vitest/node";

/** Requests and WebSockets the test page attempted since `startRequestLog` (any origin, any type). */
const requestLog: string[] = [];
const logged = new WeakSet<Page>();
const startRequestLog: BrowserCommand = ({ page }) => {
  requestLog.length = 0;
  if (logged.has(page)) return;
  logged.add(page);
  page.on("request", (request) => requestLog.push(`${request.resourceType()} ${request.url()}`));
  page.on("websocket", (socket) => requestLog.push(`websocket ${socket.url()}`));
};
const takeRequestLog: BrowserCommand = () => requestLog.splice(0);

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
    testTimeout: 60_000,
    browser: {
      enabled: true,
      headless: true,
      provider: playwright(),
      instances: [{ browser: "chromium", viewport: { width: 1440, height: 1000 } }],
      commands: { startRequestLog, takeRequestLog },
    },
  },
});
