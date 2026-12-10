import solid from "@solidjs/vite-plugin";
import tailwindcss from "@tailwindcss/vite";
import path from "node:path";
import { defineConfig } from "vite";

const target = process.env["SYMMETRY_PHOENIX_ORIGIN"] ?? "http://127.0.0.1:4000";
// A harness running the build from a sealed checkout exports this variable to keep
// Vite's optimizer cache out of the sealed revision; unset, the default is unchanged.
const toolCacheDir = process.env["SYMMETRY_TOOL_CACHE_DIR"];

export default defineConfig({
  base: "/portal/",
  plugins: [solid(), tailwindcss()],
  // @ui-sdk/solid and app code must share one @ui-sdk/core copy (ui-sdk installation docs).
  optimizeDeps: { exclude: ["@ui-sdk/core"] },
  worker: { format: "es" },
  ...(toolCacheDir ? { cacheDir: path.join(toolCacheDir, "vite") } : {}),
  build: { outDir: "dist", emptyOutDir: true, target: "es2023" },
  server: {
    host: "127.0.0.1",
    port: 5173,
    strictPort: true,
    proxy: {
      "/portal/api": { target, changeOrigin: false },
      "/api/v2": { target, changeOrigin: false },
      "/portal/socket": { target, changeOrigin: false, ws: true },
    },
  },
  preview: { host: "127.0.0.1", port: 4173, strictPort: true },
});
