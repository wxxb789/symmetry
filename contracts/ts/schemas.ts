import fs from "node:fs";
import path from "node:path";
import type { WireFailureCode } from "./wire-json.ts";

export const DRAFT_2020_12 = "https://json-schema.org/draft/2020-12/schema";

/**
 * One `generated/corpus-manifest.json` entry. `verdict` is exactly what every runtime must report for
 * the fixture; `code` is the rejection class of a raw fixture the scanner must refuse.
 */
export type CorpusEntry = {
  key: string;
  /** Relative to `contracts/`. */
  path: string;
} & (
  | { kind: "raw"; schema: null; verdict: "ok" | WireFailureCode; code: WireFailureCode | null }
  | { kind: "schema"; schema: string; verdict: "accepted" | "rejected"; code: null }
);

export type CorpusFixture = CorpusEntry & { bytes: Uint8Array };

export const generatedSchemaDirectory = (rootDir: string): string =>
  path.join(rootDir, "contracts", "generated", "schemas");

export const readSchemaSources = (rootDir: string): Map<string, unknown> => {
  const directory = generatedSchemaDirectory(rootDir);
  const sources = new Map<string, unknown>();
  for (const name of fs.readdirSync(directory).sort()) {
    if (!name.endsWith(".schema.json")) continue;
    const schemaName = name.slice(0, -".schema.json".length);
    sources.set(schemaName, JSON.parse(fs.readFileSync(path.join(directory, name), "utf8")));
  }
  return sources;
};

/** The shared cross-runtime corpus, as classified by `generate.ts`. */
export const loadCorpus = (rootDir: string): CorpusFixture[] => {
  const contracts = path.join(rootDir, "contracts");
  const manifest = JSON.parse(
    fs.readFileSync(path.join(contracts, "generated", "corpus-manifest.json"), "utf8"),
  ) as CorpusEntry[];
  return manifest.map((entry) => ({ ...entry, bytes: fs.readFileSync(path.join(contracts, entry.path)) }));
};

/** Every generated schema must declare the Draft 2020-12 dialect. */
export const assertDraft2020 = (rootDir: string): string[] => {
  const problems: string[] = [];
  for (const [name, schema] of readSchemaSources(rootDir)) {
    const dialect = (schema as Record<string, unknown>)["$schema"];
    if (dialect !== DRAFT_2020_12) {
      problems.push(`${name}: unsupported dialect ${String(dialect)}`);
    }
  }
  return problems;
};
