import path from "node:path";
import { defineConfig } from "vitest/config";

// Node-run suite: the wire decoder and WorkroomChannel property suite (Gate 6) plus
// the pure libraries. Browser-only suites live in vitest.browser.config.ts.
const toolCacheDir = process.env["SYMMETRY_TOOL_CACHE_DIR"];
const disableToolCaches = process.env["SYMMETRY_DISABLE_TOOL_CACHES"] === "1";

export default defineConfig({
  ...(toolCacheDir ? { cacheDir: path.join(toolCacheDir, "vite") } : {}),
  test: {
    include: ["src/**/*.test.ts"],
    environment: "node",
    setupFiles: ["src/test-support/setup.ts"],
    testTimeout: 10_000,
    ...(disableToolCaches ? { cache: false, fsModuleCache: false } : {}),
    ...(toolCacheDir ? { fsModuleCachePath: path.join(toolCacheDir, "vitest-fs") } : {}),
  },
});
