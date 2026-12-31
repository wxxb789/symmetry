import assert from "node:assert/strict";
import { existsSync, readdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { test } from "bun:test";
import { compareVerdicts, type Verdicts } from "../../contracts/scripts/lib/parity.ts";
import { loadCorpus } from "../../contracts/ts/schemas.ts";
import contractsChecks from "../checks/contracts.ts";
import { runProcess } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";
import { fakeContext, processResult, ROOT, tempDirs } from "./support.ts";

const tempDir = tempDirs();
// The verdicts every runtime must report, as generate.ts classified the corpus.
const expected: Verdicts = Object.fromEntries(
  loadCorpus(ROOT).map((fixture) => [fixture.key, fixture.verdict]),
);

/** A context whose Go and Mix runtimes report `verdicts`, or nothing. */
function runtimes(verdicts: Verdicts | null, code = 0) {
  const commands: string[] = [];
  const scratch: string[] = [];
  const context = fakeContext(async (command, args = [], options = {}) => {
    commands.push([command === process.execPath ? "bun" : path.basename(command).replace(/\.exe$/, ""), ...args].join(" "));
    const file = options.env?.SYMMETRY_CORPUS_VERDICTS;
    if (file) {
      scratch.push(path.dirname(file));
      if (verdicts) writeFileSync(file, JSON.stringify(verdicts));
    }
    return processResult({ code: file ? code : 0 });
  });
  return { context, commands, scratch };
}

test("the contracts group checks generation once, fetches Mix dependencies first and runs every contract test file", async () => {
  const { context, commands } = runtimes(expected);
  const { results, ok } = await executeChecks(contractsChecks.filter((check) => !check.id.startsWith("contracts.parity-")), context);
  assert.ok(ok, JSON.stringify(results));
  const ids = contractsChecks.map((check) => check.id);
  assert.ok(ids.includes("contracts.parity-go") && ids.includes("contracts.parity-elixir"));
  assert.ok(ids.indexOf("contracts.elixir-deps") < ids.indexOf("contracts.parity-elixir"));
  assert.equal(commands.filter((command) => command.endsWith("generate.ts --check")).length, 1);
  const targets = commands.filter((command) => /^bun test /.test(command)).map((command) => command.split(" ")[2]!);
  const testFiles = (readdirSync(path.join(ROOT, "contracts"), { recursive: true }) as string[])
    .map((file) => file.replaceAll("\\", "/"))
    .filter((file) => file.endsWith(".test.ts") && !file.includes("node_modules/"));
  assert.ok(testFiles.length > 0);
  for (const file of testFiles) assert.ok(targets.some((target) => `./contracts/${file}`.startsWith(target)), `${file} is not run by the gate`);
});

test("a runtime passes on identical verdicts, fails on a non-zero exit, and leaves no scratch directory", async () => {
  // One runtime per failure: both checks come from the same factory.
  for (const [id, verdicts, code, status, detail] of [
    ["contracts.parity-go", expected, 0, "PASS", /fixtures identical to Bun/],
    ["contracts.parity-go", expected, 1, "FAIL", /go contracts: .*exited 1/s],
  ] as const) {
    const { context, scratch } = runtimes(verdicts, code);
    const { results } = await executeChecks(contractsChecks.filter((check) => check.id === id), context);
    assert.equal(results[0]?.status, status, id);
    assert.match(results[0]?.detail ?? "", detail);
    assert.ok(scratch.length === 1 && !existsSync(scratch[0]!), id);
  }
}, 90_000);

test("a verdict file must cover exactly the Bun corpus with identical verdicts", () => {
  const [first = "", second = ""] = Object.keys(expected);
  const { [first]: _dropped, ...missing } = expected;
  const cases: Array<[string, unknown, RegExp]> = [
    ["a missing fixture", missing, /coverage differs.*missing \["/],
    ["an extra fixture", { ...expected, "raw/extra.json": "ok" }, /extra \["raw\/extra\.json"\]/],
    ["a different verdict", { ...expected, [second]: "something" }, /classifies 1 fixtures differently/],
    ["a non-string verdict", { ...expected, [second]: true }, /is not a string/],
    ["a non-object file", [], /not a JSON object/],
  ];
  const file = path.join(tempDir(), "verdicts.json");
  assert.throws(() => compareVerdicts("elixir", expected, file), /elixir wrote no verdict file/);
  for (const [label, content, problem] of cases) {
    writeFileSync(file, JSON.stringify(content));
    assert.throws(() => compareVerdicts("go", expected, file), problem, label);
  }
});

test("listing the gate loads no Ajv, which only jobs that installed packages have", async () => {
  const probe = `await import("./.harness/check.ts"); console.log(Object.keys(require.cache).filter((file) => /node_modules.*ajv|lib.parity\\.ts/.test(file)).length)`;
  const result = await runProcess(process.execPath, ["-e", probe], { cwd: ROOT });
  assert.equal(result.stdout.trim(), "0", result.stderr);
});
