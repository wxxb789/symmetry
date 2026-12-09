import solid from "@solidjs/vite-plugin";
import tailwindcss from "@tailwindcss/vite";
import { playwright } from "@vitest/browser-playwright";
import { defineConfig } from "vitest/config";

// Real-browser suites (Chromium via Playwright, dev build of Solid): Step 1A primitive
// behavior, Gate 3 mounted-row reactivity, Gate 5 axe-core and hostile-content checks.
export default defineConfig({
  plugins: [solid(), tailwindcss()],
  optimizeDeps: { exclude: ["@ui-sdk/core"] },
  worker: { format: "es" },
  test: {
    include: ["src/**/*.browser.test.tsx"],
    testTimeout: 60_000,
    browser: {
      enabled: true,
      headless: true,
      provider: playwright(),
      instances: [{ browser: "chromium", viewport: { width: 1440, height: 1000 } }],
    },
  },
});
