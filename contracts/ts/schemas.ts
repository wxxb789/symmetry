import fs from "node:fs";
import path from "node:path";

export type SchemaFixture = {
  schemaName: string;
  file: string;
  bytes: Uint8Array;
  expectedValid: boolean;
};

export const contractsV2Directory = (rootDir: string): string => path.join(rootDir, "contracts", "v2");

export const readSchemaSources = (rootDir: string): Map<string, unknown> => {
  const directory = contractsV2Directory(rootDir);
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
  const directory = path.join(contractsV2Directory(rootDir), "fixtures", "schema");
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
  const directory = path.join(contractsV2Directory(rootDir), "fixtures", "raw");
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

export const assertDraft7 = (rootDir: string): string[] => {
  const problems: string[] = [];
  for (const [name, schema] of readSchemaSources(rootDir)) {
    const dialect = (schema as Record<string, unknown>)["$schema"];
    if (dialect !== "http://json-schema.org/draft-07/schema#") {
      problems.push(`${name}: unsupported dialect ${String(dialect)}`);
    }
  }
  return problems;
};
