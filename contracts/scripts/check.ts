import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import process from "node:process";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { Ajv2020 } from "ajv/dist/2020.js";
import addFormats from "ajv-formats";
import { GENERATED_SCHEMA_DIR, isRecord, listJsonFiles, readJson, type JsonRecord } from "./lib/contracts.ts";
import { loadRawCorpus, loadSchemaCorpus } from "../ts/schemas.ts";
import { scanWireJson } from "../ts/wire-json.ts";
import type { WireFailureCode } from "../ts/wire-json.ts";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const ROOT_DIR = path.resolve(SCRIPT_DIR, "../..");
const ID_BASE = "https://symmetry.dev/contracts/generated/schemas";

type Verdicts = Record<string, string>;

const shellQuote = (value: string): string => (/^[A-Za-z0-9_./:\\-]+$/.test(value) ? value : `"${value.replaceAll('"', '\\"')}"`);

/** A child env that drops `GOROOT`: a mise-installed Go may point it at a different toolchain than the `go` on PATH. */
const envWithout = (keys: readonly string[], overlay: NodeJS.ProcessEnv = {}): NodeJS.ProcessEnv => {
  const env: NodeJS.ProcessEnv = {};
  for (const [name, value] of Object.entries(process.env)) {
    if (!keys.includes(name)) env[name] = value;
  }
  return { ...env, ...overlay };
};

const run = (label: string, command: string, args: readonly string[], cwd: string, env: NodeJS.ProcessEnv): void => {
  console.log(`\n== ${label}: ${command} ${args.join(" ")}`);
  const result =
    process.platform === "win32"
      ? spawnSync(`${shellQuote(command)} ${args.map(shellQuote).join(" ")}`, { cwd, env, stdio: "inherit", shell: true })
      : spawnSync(command, [...args], { cwd, env, stdio: "inherit" });
  if (result.error) {
    console.error(`${label}: failed to start ${command}: ${result.error.message}`);
    process.exit(1);
  }
  if (result.status !== 0) {
    console.error(`${label}: exit ${String(result.status)}`);
    process.exit(result.status ?? 1);
  }
};

const expectedRawCode = (file: string): WireFailureCode => {
  const name = path.basename(file);
  if (name.startsWith("duplicate-key")) return "duplicate_key";
  if (name.startsWith("invalid-utf8")) return "invalid_utf8";
  if (name.startsWith("lone-") || name.startsWith("malformed-surrogate")) return "invalid_utf8";
  if (name.startsWith("unsafe-")) return "unsafe_integer";
  if (name.startsWith("trailing-garbage")) return "trailing_data";
  if (name.startsWith("oversized")) return "payload_too_large";
  return "invalid_json";
};


const compileAjv = (): Map<string, (data: unknown) => boolean> => {
  const ajv = new Ajv2020({ strict: false, allErrors: false });
  (addFormats as unknown as (instance: Ajv2020) => void)(ajv);
  const validators = new Map<string, (data: unknown) => boolean>();
  for (const file of listJsonFiles(GENERATED_SCHEMA_DIR)) {
    const name = path.basename(file, ".schema.json");
    const schema = readJson<JsonRecord>(file);
    ajv.addSchema(schema, `${ID_BASE}/${name}.schema.json`);
  }
  for (const file of listJsonFiles(GENERATED_SCHEMA_DIR)) {
    const name = path.basename(file, ".schema.json");
    const validate = ajv.getSchema(`${ID_BASE}/${name}.schema.json`);
    if (validate === undefined) throw new Error(`Ajv2020 did not compile ${name}`);
    validators.set(name, (data) => validate(data) === true);
  }
  return validators;
};

/** Bun/TS verdicts for the whole corpus, asserted against the fixture buckets before any cross-runtime compare. */
const bunVerdicts = (): Verdicts => {
  const validators = compileAjv();
  const verdicts: Verdicts = {};

  let rawCount = 0;
  for (const fixture of loadRawCorpus(ROOT_DIR)) {
    const key = `raw/${fixture.expectedValid ? "valid" : "invalid"}/${path.basename(fixture.file)}`;
    const result = scanWireJson(fixture.bytes);
    const verdict = result.ok ? "ok" : result.code;
    if (fixture.expectedValid ? verdict !== "ok" : verdict === "ok") {
      throw new Error(`${key}: Bun verdict ${verdict} contradicts the fixture bucket`);
    }
    if (!fixture.expectedValid && verdict !== expectedRawCode(fixture.file)) {
      throw new Error(`${key}: Bun verdict ${verdict}, expected ${expectedRawCode(fixture.file)}`);
    }
    verdicts[key] = verdict;
    rawCount += 1;
  }

  let schemaCount = 0;
  for (const fixture of loadSchemaCorpus(ROOT_DIR)) {
    const key = `schema/${fixture.schemaName}/${fixture.expectedValid ? "valid" : "invalid"}/${path.basename(fixture.file)}`;
    const validate = validators.get(fixture.schemaName);
    if (validate === undefined) throw new Error(`${key}: no Ajv2020 validator for ${fixture.schemaName}`);
    const scan = scanWireJson(fixture.bytes);
    const accepted = scan.ok && validate(JSON.parse(new TextDecoder().decode(fixture.bytes)) as unknown);
    if (accepted !== fixture.expectedValid) {
      throw new Error(`${key}: Bun verdict ${accepted ? "accepted" : "rejected"} contradicts the fixture bucket`);
    }
    verdicts[key] = accepted ? "accepted" : "rejected";
    schemaCount += 1;
  }

  console.log(`bun: ${String(rawCount)} raw fixtures, ${String(schemaCount)} schema fixtures`);
  return verdicts;
};

const compare = (runtime: string, expected: Verdicts, actual: Verdicts): void => {
  const expectedKeys = Object.keys(expected).sort();
  const actualKeys = Object.keys(actual).sort();
  const missing = expectedKeys.filter((key) => !Object.hasOwn(actual, key));
  const extra = actualKeys.filter((key) => !Object.hasOwn(expected, key));
  if (missing.length > 0 || extra.length > 0) {
    throw new Error(
      `${runtime} corpus coverage differs from Bun: missing ${JSON.stringify(missing.slice(0, 10))}, extra ${JSON.stringify(extra.slice(0, 10))}`,
    );
  }
  const drift = expectedKeys.filter((key) => expected[key] !== actual[key]);
  if (drift.length > 0) {
    const detail = drift.slice(0, 10).map((key) => `${key}: bun=${String(expected[key])} ${runtime}=${String(actual[key])}`);
    throw new Error(`${runtime} classifies ${String(drift.length)} fixtures differently from Bun:\n${detail.join("\n")}`);
  }
  console.log(`${runtime}: ${String(expectedKeys.length)} fixtures identical to Bun`);
};

const readVerdicts = (file: string, runtime: string): Verdicts => {
  if (!fs.existsSync(file)) throw new Error(`${runtime} wrote no verdict file at ${file}`);
  const parsed: unknown = JSON.parse(fs.readFileSync(file, "utf8"));
  if (!isRecord(parsed)) throw new Error(`${runtime} verdict file is not a JSON object`);
  const verdicts: Verdicts = {};
  for (const [key, value] of Object.entries(parsed)) {
    if (typeof value !== "string") throw new Error(`${runtime} verdict for ${key} is not a string`);
    verdicts[key] = value;
  }
  return verdicts;
};

const main = (): void => {
  run(
    "schema sync",
    process.execPath,
    [path.join(SCRIPT_DIR, "generate.ts"), "--check"],
    ROOT_DIR,
    envWithout([]),
  );

  const bun = bunVerdicts();
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), "symmetry-parity-"));
  try {
    const goVerdictsFile = path.join(scratch, "go.json");
    run(
      "go contracts",
      process.env["SYMMETRY_GO"] ?? "go",
      ["test", "./internal/contracts", "-count=1"],
      path.join(ROOT_DIR, "daemon"),
      envWithout(["GOROOT"], { SYMMETRY_CORPUS_VERDICTS: goVerdictsFile }),
    );
    compare("go", bun, readVerdicts(goVerdictsFile, "go"));

    const elixirVerdictsFile = path.join(scratch, "elixir.json");
    run(
      "elixir contracts",
      process.env["SYMMETRY_MIX"] ?? "mix",
      ["run", "--no-start", path.join(SCRIPT_DIR, "elixir_check.exs")],
      path.join(ROOT_DIR, "control"),
      envWithout([], {
        SYMMETRY_CONTRACTS_DIR: path.join(ROOT_DIR, "contracts"),
        SYMMETRY_CORPUS_VERDICTS: elixirVerdictsFile,
      }),
    );
    compare("elixir", bun, readVerdicts(elixirVerdictsFile, "elixir"));
  } finally {
    fs.rmSync(scratch, { recursive: true, force: true });
  }

  console.log("\ncontracts:check passed");
};

main();
