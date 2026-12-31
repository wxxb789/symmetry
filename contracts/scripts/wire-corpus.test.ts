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
      entries.map((entry) => [entry.key, entry.verdict, entry.code]),
      [
        ["raw/valid/oversized.json", "ok", null],
        ...Object.keys(codes).sort().map((name) => [`raw/invalid/${name}.json`, codes[name], codes[name]]),
        ["schema/a/invalid/no.json", "rejected", null],
        ["schema/b/valid/ok.json", "accepted", null],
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

// Boundary shapes the shared fixtures do not carry. Each case edits an accepted fixture of its schema.
type Edit = (document: any) => void;
const session = (edit: Edit): Edit => (document) => edit(document.sessions[0]);
const entry = (edit: Edit): Edit => (document) => edit(document.manifest.entries[0]);

const REJECTED: Record<string, Array<[string, Edit]>> = {
  "archive-ingest-request": [
    ...["seeded_from_incarnation_seq", "seeded_up_to_turn_seq"].flatMap((key): Array<[string, Edit]> => [
      [`${key} 0`, session((s) => (s[key] = 0))],
      [`${key} null`, session((s) => (s[key] = null))],
    ]),
    ["case-folded seed key", session((s) => (s.Seeded_From_Incarnation_Seq = 1))],
    ["case-folded second seed key", session((s) => (s.Seeded_Up_To_Turn_Seq = 1))],
    ["case-folded top-level key", (d) => (d.Git_Branch = "main")],
    ["empty batch_id", (d) => (d.batch_id = "")],
    ["empty head_oid", session((s) => (s.head_oid = ""))],
    ["empty occurred_at", session((s) => (s.turns[0].occurred_at = ""))],
  ],
  "relay-stage-request": [
    ["no manifest", (d) => delete d.manifest],
    ["symlink mode", entry((e) => (e.mode = "120000"))],
    ["extra entry field", entry((e) => (e.executable = true))],
    ["20001 entries", (d) => (d.manifest.entries = Array(20001).fill(d.manifest.entries[0]))],
    ["path over 4096", entry((e) => (e.path = "a".repeat(4097)))],
    ["empty path", entry((e) => (e.path = ""))],
  ],
  "gdd-intent-create": [["no schema_version", (d) => delete d.schema_version]],
  "gdd-intent-admit": [["no schema_version", (d) => delete d.schema_version]],
  "portal-project-ref": [["null name", (d) => (d.name = null)], ["null slug", (d) => (d.slug = null)]],
  "portal-task-view": [["null project_slug", (d) => (d.project_slug = null)], ["null project_name", (d) => (d.project_name = null)]],
  "portal-created-task-view": [["null project_slug", (d) => (d.project_slug = null)]],
  "portal-workroom-overview-view": [["null project_slug", (d) => (d.project_slug = null)]],
  "portal-memory-pin-view": [["no pinned_by_user_id", (d) => delete d.pinned_by_user_id]],
};

const ACCEPTED: Record<string, Array<[string, Edit]>> = {
  "archive-ingest-request": [["seed fields present", session((s) => Object.assign(s, { seeded_from_incarnation_seq: 1, seeded_up_to_turn_seq: 1 }))]],
  "relay-stage-request": [["no entries", (d) => (d.manifest.entries = [])]],
  "room-state-updated": [["driverless projection", (d) => (d.driver = { user_id: null, revision: 1, execution_mode: "interactive", mode_generation: 1 })]],
  "workroom-join": [["driverless projection", (d) => (d.projection.driver = { user_id: null, revision: 1, execution_mode: "gdd", mode_generation: 1 })]],
};

test("boundary shapes are judged the same by Ajv2020 and valibot", () => {
  for (const [accepted, table] of [[false, REJECTED], [true, ACCEPTED]] as const) {
    for (const [name, cases] of Object.entries(table)) {
      // The workroom-join case needs the delta mode, which carries a projection.
      const base = fixturesOf(name, "valid").map(json).find((document) => name !== "workroom-join" || "projection" in document);
      assert.ok(base, name);
      for (const [label, edit] of cases) {
        const document: any = structuredClone(base);
        edit(document);
        assert.deepEqual([ajv.get(name)!(document), valibot(name, document)], [accepted, accepted], `${name}: ${label}`);
      }
    }
  }
});
