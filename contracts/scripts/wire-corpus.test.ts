import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "bun:test";
import * as v from "valibot";
import { validators } from "../ts/generated/validators/index.ts";
import { loadCorpus, type CorpusFixture } from "../ts/schemas.ts";
import { compileAjv, loadGeneratedSchemas } from "./lib/ajv.ts";
import { CONTRACTS_DIR, GENERATED_DIR, ROOT_DIR, readJson } from "./lib/contracts.ts";
import { buildCorpusManifest } from "./lib/corpus.ts";
import type { ProtocolManifest } from "./lib/manifest.ts";
import { bunVerdicts } from "./lib/parity.ts";

const schemas = loadGeneratedSchemas();
const corpus = loadCorpus(ROOT_DIR);
const ajv = compileAjv(schemas);
const valibot = (name: string, data: unknown): boolean => {
  const validator = validators[name as keyof typeof validators];
  assert.ok(validator, `${name} has no valibot validator`);
  return v.safeParse(validator, data).success;
};
const json = (fixture: CorpusFixture): Record<string, unknown> => JSON.parse(new TextDecoder().decode(fixture.bytes));
const fixturesOf = (name: string, bucket: "valid" | "invalid"): CorpusFixture[] =>
  corpus.filter((fixture) => fixture.key.startsWith(`schema/${name}/${bucket}/`));
/** An invalid fixture that says more than "unknown properties are refused". */
const specific = (fixtures: CorpusFixture[]): CorpusFixture[] => fixtures.filter((fixture) => !fixture.key.endsWith("/__unexpected.json"));

test("the committed corpus manifest matches the fixtures on disk", () => {
  assert.deepEqual(readJson(path.join(GENERATED_DIR, "corpus-manifest.json")), buildCorpusManifest(CONTRACTS_DIR, new Set(schemas.keys())));
});

test("the scanner, Ajv2020 and the generated valibot validators agree with every declared verdict", () => {
  // Throws on the first scanner or Ajv verdict that differs from the manifest.
  assert.equal(Object.keys(bunVerdicts()).length, corpus.length);
  const disagreements = corpus.filter(
    (fixture) => fixture.kind === "schema" && valibot(fixture.schema, json(fixture)) !== (fixture.verdict === "accepted"),
  );
  assert.deepEqual(disagreements.map((fixture) => fixture.key), []);
}, 60_000);

test("every schema has accepted, rejected and unknown-property fixtures and the corpus keeps its size", () => {
  for (const name of schemas.keys()) {
    assert.ok(fixturesOf(name, "valid").length > 0, `${name} has no valid fixture`);
    assert.ok(fixturesOf(name, "invalid").some((fixture) => fixture.key.endsWith("/__unexpected.json")), `${name} has no __unexpected fixture`);
  }
  assert.ok(corpus.filter((fixture) => fixture.kind === "raw").length >= 8);
  assert.ok(corpus.filter((fixture) => fixture.kind === "schema").length >= 300);
});

test("every union kind and workroom reply model has its own accepted and rejected fixtures", () => {
  for (const name of ["room-event", "run-command-frame-payload"]) {
    const kinds = Object.values(schemas.get(name)?.["$defs"] as Record<string, { properties?: { kind?: { const?: string } } }>)
      .flatMap((definition) => definition.properties?.kind?.const ?? []);
    assert.ok(kinds.length > 0, name);
    for (const kind of kinds) {
      assert.ok(fixturesOf(name, "valid").some((fixture) => json(fixture)["kind"] === kind), `${name} ${kind} valid`);
      assert.ok(specific(fixturesOf(name, "invalid")).some((fixture) => json(fixture)["kind"] === kind), `${name} ${kind} invalid`);
    }
  }
  const manifest = readJson<ProtocolManifest>(path.join(GENERATED_DIR, "protocol-manifest.json"));
  for (const channel of manifest.channels) {
    for (const reply of Object.values(channel.inbound_replies ?? {})) {
      assert.ok(specific(fixturesOf(reply, "invalid")).length > 0, `${reply} only rejects unknown properties`);
    }
  }
});

test("the manifest builder classifies by layout and file-name prefix, in a fixed order", () => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "symmetry-corpus-"));
  const write = (relative: string): void => {
    const file = path.join(root, "fixtures", relative);
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, "{}");
  };
  try {
    const codes: Record<string, string> = {
      "duplicate-key-a": "duplicate_key",
      "invalid-utf8": "invalid_utf8",
      "lone-surrogate": "invalid_utf8",
      "malformed-surrogate-pair": "invalid_utf8",
      "unsafe-integer": "unsafe_integer",
      "trailing-garbage": "trailing_data",
      oversized: "payload_too_large",
      "leading-zero": "invalid_json",
    };
    for (const name of Object.keys(codes)) write(`raw/invalid/${name}.json`);
    write("raw/valid/oversized.json");
    write("schema/b/valid/ok.json");
    write("schema/a/invalid/no.json");
    const entries = buildCorpusManifest(root, new Set(["a", "b"]));
    assert.deepEqual(
      entries.map((entry) => [entry.key, entry.verdict]),
      [
        ["raw/valid/oversized.json", "ok"],
        ...Object.keys(codes).sort().map((name) => [`raw/invalid/${name}.json`, codes[name]]),
        ["schema/a/invalid/no.json", "rejected"],
        ["schema/b/valid/ok.json", "accepted"],
      ],
    );
    const strays: Array<[string, RegExp]> = [
      ["schema/unknown/valid/x.json", /no generated schema of that name/],
      ["schema/a/x.json", /unexpected corpus entries x\.json/],
      ["raw/valid/notes.txt", /fixtures are \.json files/],
    ];
    for (const [relative, problem] of strays) {
      write(relative);
      assert.throws(() => buildCorpusManifest(root, new Set(["a", "b"])), problem);
      fs.rmSync(path.join(root, "fixtures", relative.startsWith("schema/unknown") ? "schema/unknown" : relative), { recursive: true });
    }
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

// The one boundary a shared fixture cannot carry: 20001 entries exceed the scanner's byte cap.
test("a relay manifest over 20000 entries is rejected by Ajv2020 and valibot", () => {
  const base: any = json(fixturesOf("relay-stage-request", "valid")[0]!);
  base.manifest.entries = Array(20001).fill(base.manifest.entries[0]);
  const bounded = { ...base, manifest: { ...base.manifest, entries: base.manifest.entries.slice(0, 20000) } };
  for (const [document, accepted] of [[bounded, true], [base, false]] as const) {
    assert.deepEqual([ajv.get("relay-stage-request")!(document), valibot("relay-stage-request", document)], [accepted, accepted]);
  }
});
