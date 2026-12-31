import assert from "node:assert/strict";
import { test } from "bun:test";
import { findTrackedJavaScript, scanPackageScripts, scanToolingSource, scanWorkflowRuns } from "../checks/no-javascript.ts";

test("tracked JavaScript of any module flavour is found", () => {
  assert.deepEqual(findTrackedJavaScript(["a.js", "b.MJS", "c.cjs", "d.ts", "e.json", "f.jsx.snap"]), ["a.js", "b.MJS", "c.cjs"]);
});

test("npm and npx commands are violations in scripts, workflow run blocks and tooling source", () => {
  for (const command of ["npm ci", "npx tsc", "/usr/bin/npm install", "bun i && ./node_modules/.bin/npx x"]) {
    const manifest = { scripts: { build: command } };
    assert.equal(scanPackageScripts("package.json", JSON.stringify(manifest), manifest).length, 1, command);
    const workflow = { jobs: { a: { steps: [{ run: command }] } } };
    assert.equal(scanWorkflowRuns("ci.yml", `run: ${command}`, workflow).length, 1, command);
  }
  assert.deepEqual(scanToolingSource("a.ts", "const a = 1;\n\n// run npm ci\nexec('npx x')"), [
    { file: "a.ts", line: 3, command: "npm" },
    { file: "a.ts", line: 4, command: "npx" },
  ]);
});

test("a command in a multi-line run block is reported on its own line", () => {
  const raw = "jobs:\n  a:\n    steps:\n      - run: |\n          echo one\n          npm ci\n";
  assert.deepEqual(scanWorkflowRuns("ci.yml", raw, Bun.YAML.parse(raw)), [{ file: "ci.yml", line: 6, command: "npm ci" }]);
});

test("package aliases, registry URLs and ecosystem names are not commands", () => {
  const source = [
    '"typescript": "npm:@typescript/typescript6@6"',
    "https://registry.npmjs.org/a",
    "package-ecosystem: npm-shrinkwrap",
    "const npmrc = readNpm()",
    "cache/_npx/x",
  ].join("\n");
  assert.deepEqual(scanToolingSource("a.ts", source), []);
  const manifest = { dependencies: { t: "npm:t@1" }, scripts: { a: "bun run x" } };
  assert.deepEqual(scanPackageScripts("package.json", JSON.stringify(manifest), manifest), []);
});
