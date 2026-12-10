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
    testTimeout: 60_000,
    ...(disableToolCaches ? { cache: false, fsModuleCache: false } : {}),
    ...(toolCacheDir ? { fsModuleCachePath: path.join(toolCacheDir, "vitest-fs") } : {}),
    coverage: {
      provider: "v8",
      include: ["src/lib/wire-json.ts", "src/lib/workroom-channel.ts", "src/lib/lru.ts", "src/lib/search-spans.ts"],
      reporter: ["text-summary", "lcov"],
      reportsDirectory: toolCacheDir ? path.join(toolCacheDir, "coverage") : "coverage",
      // CI (coverage-frontend) floors carried over from the previous frontend (rf-w6-12) and
      // applied to the node-run core: the wire decoder, the WorkroomChannel reducer and
      // their pure helpers. Browser-only modules are covered by the browser gates instead.
      thresholds: {
        lines: 93.55,
        functions: 90.12,
        branches: 83.12,
      },
    },
  },
});
