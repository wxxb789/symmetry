/**
 * Cross-runtime corpus parity: every runtime exports one verdict per fixture and must agree with the
 * Bun/TS verdicts. The harness `contracts.parity-*` checks run the other runtimes.
 */
import fs from "node:fs";
import { compileAjv } from "./ajv.ts";
import { ROOT_DIR, isRecord } from "./contracts.ts";
import { loadCorpus } from "../../ts/schemas.ts";
import { scanWireJson } from "../../ts/wire-json.ts";

export type Verdicts = Record<string, string>;

/** Bun/TS verdicts for the whole corpus, asserted against the manifest before any cross-runtime compare. */
export const bunVerdicts = (): Verdicts => {
  const validators = compileAjv();
  const verdicts: Verdicts = {};

  for (const fixture of loadCorpus(ROOT_DIR)) {
    const scan = scanWireJson(fixture.bytes);
    let verdict: string;
    if (fixture.kind === "raw") {
      verdict = scan.ok ? "ok" : scan.code;
    } else {
      const validate = validators.get(fixture.schema);
      if (validate === undefined) throw new Error(`${fixture.key}: no Ajv2020 validator for ${fixture.schema}`);
      const accepted = scan.ok && validate(JSON.parse(new TextDecoder().decode(fixture.bytes)) as unknown);
      verdict = accepted ? "accepted" : "rejected";
    }
    if (verdict !== fixture.verdict) {
      throw new Error(`${fixture.key}: Bun verdict ${verdict}, expected ${fixture.verdict}`);
    }
    verdicts[fixture.key] = verdict;
  }

  return verdicts;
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

/** Throws unless the runtime's verdict file covers exactly the Bun corpus with identical verdicts. */
export const compareVerdicts = (runtime: string, expected: Verdicts, file: string): string => {
  const actual = readVerdicts(file, runtime);
  const expectedKeys = Object.keys(expected).sort();
  const missing = expectedKeys.filter((key) => !Object.hasOwn(actual, key));
  const extra = Object.keys(actual).sort().filter((key) => !Object.hasOwn(expected, key));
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
  return `${String(expectedKeys.length)} fixtures identical to Bun`;
};
