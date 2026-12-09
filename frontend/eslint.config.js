// Gate 1 (frontend-solid2-ui-dx.md §5): typescript-eslint (type-checked, strict) plus
// eslint-plugin-solid's Solid 2 strict preset. `pnpm lint` runs oxlint first and
// both with --max-warnings 0.
import js from "@eslint/js";
import solid from "eslint-plugin-solid/configs/v2-strict";
import globals from "globals";
import tseslint from "typescript-eslint";

export default tseslint.config(
  { ignores: ["dist/", "dist-perf/", "storybook-static/", "coverage/", ".vitest/", "node_modules/"] },
  js.configs.recommended,
  {
    files: ["**/*.{ts,tsx}"],
    extends: [tseslint.configs.strictTypeChecked, solid],
    languageOptions: {
      globals: globals.browser,
      parserOptions: { projectService: true, tsconfigRootDir: import.meta.dirname },
    },
    rules: {
      // Template literals interpolate only numbers converted explicitly or strings.
      "@typescript-eslint/restrict-template-expressions": ["error", { allowNumber: false }],
      // `onClick={() => setOpen(false)}` is the Solid idiom; block bodies add noise only.
      "@typescript-eslint/no-confusing-void-expression": ["error", { ignoreArrowShorthand: true }],
    },
  },
  {
    files: ["**/*.{js,mjs}"],
    languageOptions: { globals: { ...globals.node, ...globals.browser } },
  },
);
