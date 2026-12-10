import path from "node:path";
import { mergeConfig } from "vite";
import base from "./vite.config.ts";

// Production build of the Gate 4 harness (perf/index.html) into its own directory;
// never staged into control/priv/static/portal.
export default mergeConfig(base, {
  root: path.resolve(import.meta.dirname, "perf"),
  base: "/",
  publicDir: false,
  build: { outDir: path.resolve(import.meta.dirname, "dist-perf"), emptyOutDir: true },
  preview: { port: 4174 },
});
