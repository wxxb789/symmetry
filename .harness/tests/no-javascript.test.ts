import assert from "node:assert/strict";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import noJavaScriptChecks, { findTrackedJavaScript, scanPackageScripts, scanToolingSource, scanWorkflowRuns } from "../checks/no-javascript.ts";
import { makeContext } from "../lib/process.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

// The check shells out to `git ls-files` twice and reads every tooling file, which exceeds
// Bun's 5s default on a cold, loaded runner even though its own budget is far smaller.
test(
  "the committed tree has no tracked JavaScript and no npm/npx commands",
  async () => {
    const check = noJavaScriptChecks[0];
    assert.ok(check);
    const result = await check.run(makeContext(ROOT));
    assert.equal(result.status, "PASS");
    assert.match(result.detail ?? "", /0 npm\/npx commands/);
  },
  60_000,
);

test("findTrackedJavaScript rejects .js, .mjs and .cjs but not TypeScript", () => {
  assert.deepEqual(findTrackedJavaScript(["a.js", "b.mjs", "c.cjs", "d.ts", "e.tsx", "f.json"]), ["a.js", "b.mjs", "c.cjs"]);
  assert.deepEqual(findTrackedJavaScript(["only.ts", "only.tsx"]), []);
});

test("scanPackageScripts rejects npm/npx scripts and permits aliases outside scripts", () => {
  const raw = JSON.stringify({
    scripts: { build: "npm run build", test: "npx tsc --noEmit", ok: "bun run .harness/check.ts", pnpm: "pnpm install --frozen-lockfile" },
    dependencies: { typescript: "npm:@typescript/typescript6@6.0.2" },
  });
  const manifest: unknown = JSON.parse(raw);
  const violations = scanPackageScripts("package.json", raw, manifest);
  assert.deepEqual(
    violations.map((entry) => entry.command),
    ["scripts.build: npm run build", "scripts.test: npx tsc --noEmit"],
  );
});

test("scanPackageScripts reports the manifest line of each offending script", () => {
  const raw = ['{', '  "scripts": {', '    "build": "npm run build"', '  }', '}'].join("\n");
  const violations = scanPackageScripts("package.json", raw, JSON.parse(raw) as unknown);
  assert.equal(violations.length, 1);
  assert.equal(violations[0]?.line, 3);
});

test("scanWorkflowRuns rejects npm/npx run steps and ignores dependency-ecosystem names", () => {
  const raw = [
    "jobs:",
    "  build:",
    "    steps:",
    "      - run: pnpm install --frozen-lockfile",
    "      - run: npm ci",
    "      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1",
    "        run: npx playwright install chromium",
  ].join("\n");
  const violations = scanWorkflowRuns("ci.yml", raw, Bun.YAML.parse(raw));
  assert.deepEqual(
    violations.map((entry) => [entry.line, entry.command]),
    [
      [5, "npm ci"],
      [7, "npx playwright install chromium"],
    ],
  );
  assert.deepEqual(scanWorkflowRuns("dependabot.yml", "updates:\n  - package-ecosystem: npm\n", { updates: [{ "package-ecosystem": "npm" }] }), []);
});

test("scanWorkflowRuns reports the offending line inside a multi-line run block", () => {
  const raw = [
    "jobs:",
    "  build:",
    "    steps:",
    "      - name: install",
    "        run: |",
    "          pnpm install --frozen-lockfile",
    "          npx playwright install chromium",
  ].join("\n");
  const violations = scanWorkflowRuns("ci.yml", raw, Bun.YAML.parse(raw));
  assert.deepEqual(
    violations.map((entry) => [entry.line, entry.command]),
    [[7, "npx playwright install chromium"]],
  );
});

test("scanPackageScripts rejects a path-qualified package manager binary", () => {
  const raw = JSON.stringify({
    scripts: {
      build: "./node_modules/.bin/npm run build",
      typecheck: "/usr/local/bin/npx tsc --noEmit",
      ok: "pnpm install --frozen-lockfile",
    },
  });
  const violations = scanPackageScripts("package.json", raw, JSON.parse(raw) as unknown);
  assert.deepEqual(
    violations.map((entry) => entry.command),
    ["scripts.build: ./node_modules/.bin/npm run build", "scripts.typecheck: /usr/local/bin/npx tsc --noEmit"],
  );
});

test("scanWorkflowRuns rejects a path-qualified package manager binary", () => {
  const raw = ["jobs:", "  build:", "    steps:", "      - run: /opt/tools/npx playwright install"].join("\n");
  const violations = scanWorkflowRuns("ci.yml", raw, Bun.YAML.parse(raw));
  assert.deepEqual(
    violations.map((entry) => [entry.line, entry.command]),
    [[4, "/opt/tools/npx playwright install"]],
  );
});

test("scanToolingSource rejects bare commands and permits paths, aliases and identifiers", () => {
  const source = [
    'const bad = spawnSync("npm", ["install"]);',
    "const alsoBad = `npx playwright install`;",
    'const path = "https://registry.npmjs.org/a";',
    'const tarball = "https://pkgs.example.test/npm/a.tgz";',
    'const alias = "npm:@typescript/typescript6@6.0.2";',
    'const good = spawnSync("bun", ["run", "x.ts"]);',
  ].join("\n");
  const violations = scanToolingSource("scripts/x.ts", source);
  assert.deepEqual(
    violations.map((entry) => [entry.line, entry.command]),
    [
      [1, "npm"],
      [2, "npx"],
    ],
  );
});

test("scanToolingSource keeps scanning after a match so later lines are reported once each", () => {
  const violations = scanToolingSource("x.sh", ["echo ok", "npm ci", "echo ok", "npm install -g pnpm"].join("\n"));
  assert.deepEqual(
    violations.map((entry) => [entry.line, entry.command]),
    [
      [2, "npm"],
      [4, "npm"],
    ],
  );
});
