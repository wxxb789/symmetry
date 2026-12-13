import fs from "node:fs";
import path from "node:path";
import type { WireFailureCode } from "./wire-json.ts";

export const DRAFT_2020_12 = "https://json-schema.org/draft/2020-12/schema";

export type SchemaFixture = {
  schemaName: string;
  file: string;
  bytes: Uint8Array;
  expectedValid: boolean;
};

export const generatedSchemaDirectory = (rootDir: string): string =>
  path.join(rootDir, "contracts", "generated", "schemas");

export const fixtureDirectory = (rootDir: string): string => path.join(rootDir, "contracts", "fixtures");

/** The rejection class each raw fixture file name declares, independent of any scanner. */
export const expectedRawCode = (file: string): WireFailureCode => {
  const name = path.basename(file);
  if (name.startsWith("duplicate-key")) return "duplicate_key";
  if (name.startsWith("invalid-utf8")) return "invalid_utf8";
  if (name.startsWith("lone-") || name.startsWith("malformed-surrogate")) return "invalid_utf8";
  if (name.startsWith("unsafe-")) return "unsafe_integer";
  if (name.startsWith("trailing-garbage")) return "trailing_data";
  if (name.startsWith("oversized")) return "payload_too_large";
  return "invalid_json";
};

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

const listJsonFiles = (directory: string): string[] => {
  if (!fs.existsSync(directory)) return [];
  const entries: string[] = [];
  for (const entry of fs.readdirSync(directory, { withFileTypes: true })) {
    const full = path.join(directory, entry.name);
    if (entry.isDirectory()) entries.push(...listJsonFiles(full));
    else if (entry.name.endsWith(".json")) entries.push(full);
  }
  return entries.sort();
};

export const loadSchemaCorpus = (rootDir: string): SchemaFixture[] => {
  const directory = path.join(fixtureDirectory(rootDir), "schema");
  const fixtures: SchemaFixture[] = [];
  for (const schemaName of fs.readdirSync(directory).sort()) {
    for (const [bucket, expectedValid] of [
      ["valid", true],
      ["invalid", false],
    ] as const) {
      for (const file of listJsonFiles(path.join(directory, schemaName, bucket))) {
        fixtures.push({ schemaName, file, bytes: fs.readFileSync(file), expectedValid });
      }
    }
  }
  return fixtures;
};

export const loadRawCorpus = (rootDir: string): Array<{ file: string; bytes: Uint8Array; expectedValid: boolean }> => {
  const directory = path.join(fixtureDirectory(rootDir), "raw");
  const fixtures: Array<{ file: string; bytes: Uint8Array; expectedValid: boolean }> = [];
  for (const [bucket, expectedValid] of [
    ["valid", true],
    ["invalid", false],
  ] as const) {
    for (const file of listJsonFiles(path.join(directory, bucket))) {
      fixtures.push({ file, bytes: fs.readFileSync(file), expectedValid });
    }
  }
  return fixtures;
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
