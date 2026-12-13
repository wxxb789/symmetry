import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import { Ajv, type ValidateFunction } from "ajv";
import * as v from "valibot";
import { scanWireJson } from "../ts/wire-json.ts";
import type { WireFailureCode } from "../ts/wire-json.ts";
import {
  assertDraft7,
  contractsV2Directory,
  loadRawCorpus,
  loadSchemaCorpus,
  readSchemaSources,
} from "../ts/schemas.ts";
import { typedEnvelopes } from "../ts/envelopes.ts";
import type { TypedEnvelopeName } from "../ts/envelopes.ts";

const compileSchemas = (rootDir: string): Map<string, ValidateFunction> => {
  const ajv = new Ajv({ strict: false, allErrors: false });
  const validators = new Map<string, ValidateFunction>();
  for (const [name, schema] of readSchemaSources(rootDir)) {
    validators.set(name, ajv.compile(schema as object));
  }
  return validators;
};

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const ROOT_DIR = path.resolve(SCRIPT_DIR, "../..");
const V2_DIR = contractsV2Directory(ROOT_DIR);
const GENERATED_DIR = path.join(ROOT_DIR, "contracts", "generated", "schemas");
const DAEMON_DIR = path.join(ROOT_DIR, "daemon", "internal", "contracts", "schemas");

// JSON Schema minLength/maxLength count code points, so the valibot schemas are looked up by name.
const envelopeFor = (name: string): (typeof typedEnvelopes)[TypedEnvelopeName] | undefined =>
  Object.hasOwn(typedEnvelopes, name) ? typedEnvelopes[name as TypedEnvelopeName] : undefined;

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

test("every v2 schema declares JSON Schema Draft 7", () => {
  assert.deepEqual(assertDraft7(ROOT_DIR), []);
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

test("schema corpus passes raw scanning then Draft 7 validation", () => {
  const validators = compileSchemas(ROOT_DIR);
  const fixtures = loadSchemaCorpus(ROOT_DIR);
  assert.ok(fixtures.length >= 20, `expected at least 20 schema fixtures, found ${String(fixtures.length)}`);
  for (const fixture of fixtures) {
    const scan = scanWireJson(fixture.bytes);
    if (!scan.ok) {
      assert.equal(fixture.expectedValid, false, `${fixture.file}: valid fixture failed raw scanning (${scan.code})`);
      continue;
    }
    const validator = validators.get(fixture.schemaName);
    assert.ok(validator, `no compiled validator for ${fixture.schemaName}`);
    const data: unknown = JSON.parse(new TextDecoder().decode(fixture.bytes));
    const accepted = validator(data) === true;
    assert.equal(accepted, fixture.expectedValid, `${fixture.file}: schema verdict mismatch`);
  }
});

test("typed valibot envelopes agree with the schema corpus", () => {
  const fixtures = loadSchemaCorpus(ROOT_DIR).filter((fixture) => Object.hasOwn(typedEnvelopes, fixture.schemaName));
  assert.ok(fixtures.length >= 8, `expected typed envelope fixtures, found ${String(fixtures.length)}`);
  for (const fixture of fixtures) {
    const schema = envelopeFor(fixture.schemaName);
    assert.ok(schema, `typed envelope missing for ${fixture.schemaName}`);
    if (!scanWireJson(fixture.bytes).ok) {
      assert.equal(fixture.expectedValid, false);
      continue;
    }
    const data: unknown = JSON.parse(new TextDecoder().decode(fixture.bytes));
    const accepted = v.safeParse(schema, data).success;
    assert.equal(accepted, fixture.expectedValid, `${fixture.file}: valibot verdict mismatch`);
  }
});

const harnessWorktreeEnvelopes = [
  "harness-bundle",
  "harness-bundle-publish",
  "harness-approval",
  "harness-approvals",
  "harness-report",
  "harness-drift",
  "harness-merge-proposal",
  "harness-merge-proposal-ack",
  "harness-proposal-consent",
  "harness-team-credential",
  "worktree-registration",
  "worktree-ack",
  "worktree-claim",
  "worktree-release",
  "worktree-heartbeat",
  "worktree-heartbeat-ack",
];

test("every harness and worktree envelope is typed and runs both fixtures", () => {
  const corpus = loadSchemaCorpus(ROOT_DIR);
  for (const name of harnessWorktreeEnvelopes) {
    const schema = envelopeFor(name);
    assert.ok(schema, `typed envelope missing for ${name}`);
    const fixtures = corpus.filter((fixture) => fixture.schemaName === name);
    const valid = fixtures.filter((fixture) => fixture.expectedValid);
    const invalid = fixtures.filter((fixture) => !fixture.expectedValid);
    assert.ok(valid.length >= 1, `${name} has no positive fixture`);
    assert.ok(invalid.length >= 1, `${name} has no negative fixture`);

    for (const fixture of fixtures) {
      if (!scanWireJson(fixture.bytes).ok) {
        assert.equal(fixture.expectedValid, false);
        continue;
      }
      const data: unknown = JSON.parse(new TextDecoder().decode(fixture.bytes));
      const accepted: boolean = v.safeParse(schema, data).success;
      assert.equal(accepted, fixture.expectedValid, `${fixture.file}: valibot verdict mismatch`);
    }
  }
});
