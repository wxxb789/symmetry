import { defineConfig } from "vite";

export default defineConfig({
  base: "/portal/assets/",
  build: {
    outDir: "../control/priv/static/portal",
    emptyOutDir: true,
  },
  server: {
    port: 5173,
    proxy: {
      "/api": "http://127.0.0.1:4000",
      "/portal/api": "http://127.0.0.1:4000",
      "/socket": { target: "ws://127.0.0.1:4000", ws: true },
    },
  },
});
