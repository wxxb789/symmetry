# Unified TypeScript + Bun/pnpm Tooling With Zero JavaScript Files and Zero npm

All non-Elixir, non-Go scripts, configuration files, contract tooling, emitters, frontend build/gate scripts, and tests in the repository must be strict TypeScript (`.ts` / `.tsx`) executed via Bun or pnpm (`pnpm` workspace + `bun` script/test runner). Zero `.js`, `.mjs`, or `.cjs` files and zero `npm` CLI invocations are permitted in the repository.

## Considered Options

- **Keep Node `.mjs` scripts alongside Bun `.ts` harness**: Leaves two JS runtimes (`node --test` vs `bun test`), untyped scripts (`contracts/scripts/*.mjs`, `frontend/scripts/*.mjs`, `scripts/render-seo-assets.mjs`), and duplicate `setup-node` + `setup-bun` CI boilerplate.
- **Replace pnpm with Bun workspaces completely**: Possible, though `pnpm@12` is already pinned for workspace resolution and Vite/Storybook/Vitest compatibility; keeping `pnpm` for package install/workspace linking and `bun` for script execution and tests delivers speed and disk efficiency without breaking Solid 2 / Vite 8 / Vitest browser tooling.

## Consequences

- The 8 remaining `.js`/`.mjs` files (`contracts/scripts/{generate,check,contracts.test}.mjs`, `frontend/scripts/{perf-gate,stage-assets,storybook-gate}.mjs`, `frontend/eslint.config.js`, `scripts/render-seo-assets.mjs`) are migrated to strict TypeScript and deleted.
- `.harness/checks/hygiene.ts` enforces a standing repository gate rejecting tracked `.js`/`.mjs`/`.cjs` files (`git ls-files '*.js' '*.mjs' '*.cjs'`) and `npm`/`npx` CLI invocations (e.g. `\bnpm\s+(run|install|ci|exec|test|publish|pack|update|audit)\b` and `\bnpx\b`) across scripts, `package.json` `scripts`, and CI workflows, while explicitly allowing `npm:` package-alias specifiers in `dependencies`/`devDependencies` (such as `frontend/package.json`'s `"typescript": "npm:@typescript/typescript6@6.0.2"`).
- `package.json` scripts and `.harness/checks/contracts.ts` run on `bun` / `pnpm` directly rather than `node`. `frontend/eslint.config.ts` runs via `bunx --bun eslint` (or with explicit `jiti` if invoked via Node/pnpm) so ESLint TypeScript config loading succeeds deterministically locally and in CI.
