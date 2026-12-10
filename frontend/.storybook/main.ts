import type { StorybookConfig } from "storybook-solidjs-vite";

const config: StorybookConfig = {
  framework: { name: "storybook-solidjs-vite", options: { docgen: false } },
  stories: ["../src/**/*.stories.tsx"],
  addons: ["@storybook/addon-a11y"],
  core: { disableTelemetry: true },
  features: { experimentalCodeExamples: false },
  // The app's Vite config (Solid plugin, styling engine, optimizeDeps) is merged in by
  // @storybook/builder-vite; only the Phoenix `/portal/` base must not apply here.
  viteFinal: (viteConfig) => ({ ...viteConfig, base: "./" }),
};

export default config;
