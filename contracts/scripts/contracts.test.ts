import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import { compileAjv } from "./lib/ajv.ts";
import type { ProtocolManifest } from "./lib/manifest.ts";
import { protocolTransitions } from "./lib/transitions.ts";
import { scanWireJson } from "../ts/wire-json.ts";
import { DRAFT_2020_12, assertDraft2020, expectedRawCode, loadRawCorpus, loadSchemaCorpus, readSchemaSources } from "../ts/schemas.ts";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const ROOT_DIR = path.resolve(SCRIPT_DIR, "../..");
const GENERATED_DIR = path.join(ROOT_DIR, "contracts", "generated", "schemas");
const DAEMON_DIR = path.join(ROOT_DIR, "daemon", "internal", "contracts", "schemas");

test("daemon transition coverage rejects a missing HTTP or Channel annotation", () => {
  const protocol = fs.readFileSync(path.join(ROOT_DIR, "contracts", "protocol.md"), "utf8");
  const manifest = JSON.parse(fs.readFileSync(path.join(ROOT_DIR, "contracts", "generated", "protocol-manifest.json"), "utf8")) as ProtocolManifest;
  const admit = manifest.http.find((op) => op.operation_id === "Workrooms_admitNextRun");
  assert.ok(admit);
  delete admit["x-transition"];
  assert.throws(() => protocolTransitions(protocol, manifest), /Workrooms_admitNextRun: missing x-transition/);

  admit["x-transition"] = "admit-run";
  const workroom = manifest.channels.find((channel) => channel.topic === "workroom:*");
  assert.ok(workroom?.["x-idempotency-key"]);
  delete workroom["x-idempotency-key"]["run:chunk"];
  assert.throws(() => protocolTransitions(protocol, manifest), /workroom:\*\/run:chunk: missing x-idempotency-key/);
});

test("daemon transition coverage rejects an unrouted record_progress row", () => {
  const protocol = fs.readFileSync(path.join(ROOT_DIR, "contracts", "protocol.md"), "utf8");
  const manifest = JSON.parse(fs.readFileSync(path.join(ROOT_DIR, "contracts", "generated", "protocol-manifest.json"), "utf8")) as ProtocolManifest;
  const claimed = `${protocol}
| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| record-progress | daemon | Runs_recordProgress | run_id | matching | Claimed → running. |
`;
  assert.throws(() => protocolTransitions(claimed, manifest), /shipped daemon transition record-progress has no matching route/);
});

test("every generated schema declares JSON Schema Draft 2020-12", () => {
  assert.deepEqual(assertDraft2020(ROOT_DIR), []);
  const sources = readSchemaSources(ROOT_DIR);
  assert.ok(sources.size >= 47, `expected at least 47 schemas, found ${String(sources.size)}`);
  for (const [name, schema] of sources) {
    assert.equal((schema as Record<string, unknown>)["$schema"], DRAFT_2020_12, `${name}: unexpected dialect`);
  }
});

test("the shared Ajv2020 instance compiles every generated schema", () => {
  const validators = compileAjv();
  const generated = readSchemaSources(ROOT_DIR);
  assert.deepEqual([...validators.keys()].sort(), [...generated.keys()].sort());
  const protocolVersion = validators.get("protocol-version");
  assert.ok(protocolVersion !== undefined, "no protocol-version validator");
  assert.equal(protocolVersion("2.1.0"), true);
  assert.equal(protocolVersion("2.0.0"), true);
  assert.equal(protocolVersion("2.1"), false);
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
