import path from "node:path";
import { defineConfig } from "vitest/config";

// Node-run suite: the wire decoder and WorkroomChannel property suite (Gate 6) plus
// the pure libraries. Browser-only suites live in vitest.browser.config.ts.
const toolCacheDir = process.env["SYMMETRY_TOOL_CACHE_DIR"];
const disableToolCaches = process.env["SYMMETRY_DISABLE_TOOL_CACHES"] === "1";

// Solid's `node` export is its server build, where writes land at once and `onSettled` never runs.
// These suites test the client reactivity that ships, so resolve what the browser resolves.
const conditions = ["browser", "development"];

export default defineConfig({
  ssr: { resolve: { conditions, externalConditions: conditions } },
  ...(toolCacheDir ? { cacheDir: path.join(toolCacheDir, "vite") } : {}),
  test: {
    include: ["src/**/*.test.ts"],
    environment: "node",
    setupFiles: ["src/test-support/setup.ts"],
    // Restored before the next test, so `onTestFinished` cleanups still see the stubs.
    unstubGlobals: true,
    testTimeout: 10_000,
    ...(disableToolCaches ? { cache: false, fsModuleCache: false } : {}),
    ...(toolCacheDir ? { fsModuleCachePath: path.join(toolCacheDir, "vitest-fs") } : {}),
  },
});
