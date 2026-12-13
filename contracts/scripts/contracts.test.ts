import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import { scanWireJson } from "../ts/wire-json.ts";
import type { WireFailureCode } from "../ts/wire-json.ts";
import { DRAFT_2020_12, assertDraft2020, loadRawCorpus, loadSchemaCorpus, readSchemaSources } from "../ts/schemas.ts";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const ROOT_DIR = path.resolve(SCRIPT_DIR, "../..");
const GENERATED_DIR = path.join(ROOT_DIR, "contracts", "generated", "schemas");
const DAEMON_DIR = path.join(ROOT_DIR, "daemon", "internal", "contracts", "schemas");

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

test("every generated schema declares JSON Schema Draft 2020-12", () => {
  assert.deepEqual(assertDraft2020(ROOT_DIR), []);
  const sources = readSchemaSources(ROOT_DIR);
  assert.ok(sources.size >= 47, `expected at least 47 schemas, found ${String(sources.size)}`);
  for (const [name, schema] of sources) {
    assert.equal((schema as Record<string, unknown>)["$schema"], DRAFT_2020_12, `${name}: unexpected dialect`);
  }
});

test("generated protocol schemas and daemon copies are byte-identical", () => {
  const sources = fs.readdirSync(GENERATED_DIR).filter((name) => name.endsWith(".schema.json")).sort();
  assert.ok(sources.length >= 47, `expected at least 47 schemas, found ${String(sources.length)}`);
  for (const name of sources) {
    const copy = path.join(DAEMON_DIR, name);
    assert.ok(fs.existsSync(copy), `missing daemon copy ${name}`);
    assert.ok(fs.readFileSync(copy).equals(fs.readFileSync(path.join(GENERATED_DIR, name))), `drift in ${name}`);
  }
  const copies = fs.readdirSync(DAEMON_DIR).filter((name) => name.endsWith(".json")).sort();
  assert.deepEqual(copies, sources);
});

test("raw wire corpus verdicts are identical to the declared policy", () => {
  const fixtures = loadRawCorpus(ROOT_DIR);
  assert.ok(fixtures.length >= 8, `expected at least 8 raw fixtures, found ${String(fixtures.length)}`);
  for (const fixture of fixtures) {
    const result = scanWireJson(fixture.bytes);
    if (fixture.expectedValid) {
      assert.ok(result.ok, `${fixture.file}: expected valid wire JSON, got ${result.ok ? "" : result.code}`);
    } else {
      assert.ok(!result.ok, `${fixture.file}: expected rejection`);
      if (!result.ok) assert.equal(result.code, expectedRawCode(fixture.file), `${fixture.file}: unexpected rejection class`);
    }
  }
});

test("every schema fixture targets an exported generated schema", () => {
  const sources = readSchemaSources(ROOT_DIR);
  const fixtures = loadSchemaCorpus(ROOT_DIR);
  assert.ok(fixtures.length >= 20, `expected at least 20 schema fixtures, found ${String(fixtures.length)}`);
  for (const fixture of fixtures) {
    assert.ok(sources.has(fixture.schemaName), `${fixture.file}: schema ${fixture.schemaName} is not generated`);
  }
});
