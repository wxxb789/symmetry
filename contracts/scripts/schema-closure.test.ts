import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "bun:test";
import { assertDraft2020, generatedSchemaDirectory } from "../ts/schemas.ts";
import { compileAjv, loadGeneratedSchemas, SCHEMA_ID_BASE } from "./lib/ajv.ts";
import { GENERATED_DIR, ROOT_DIR, isRecord, readJson, type JsonRecord } from "./lib/contracts.ts";
import type { ProtocolManifest } from "./lib/manifest.ts";
import { validatesObject } from "./lib/normalize.ts";

const schemas = loadGeneratedSchemas();
const COMPOSITION = ["allOf", "anyOf", "oneOf"] as const;
const branches = (node: JsonRecord): unknown[] => COMPOSITION.flatMap((key) => (Array.isArray(node[key]) ? (node[key] as unknown[]) : []));

test("every generated schema is Draft 2020-12 with a canonical $id and compiles in the shared Ajv set", () => {
  assert.deepEqual(assertDraft2020(ROOT_DIR), []);
  for (const [name, schema] of schemas) assert.equal(schema["$id"], `${SCHEMA_ID_BASE}/${name}.schema.json`);
  assert.equal(compileAjv(schemas).size, schemas.size);
});

test("a schema of another dialect is reported by name", () => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "symmetry-dialect-"));
  try {
    const directory = generatedSchemaDirectory(root);
    fs.mkdirSync(directory, { recursive: true });
    fs.writeFileSync(path.join(directory, "old.schema.json"), JSON.stringify({ $schema: "http://json-schema.org/draft-07/schema#" }));
    assert.deepEqual(assertDraft2020(root), ["old: unsupported dialect http://json-schema.org/draft-07/schema#"]);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test("objects are closed: flat ones by additionalProperties, composed ones by unevaluatedProperties", () => {
  for (const [name, schema] of schemas) {
    const composed = branches(schema);
    const properties = isRecord(schema["properties"]) ? Object.keys(schema["properties"]).length : 0;
    if (composed.length > 0) {
      // A union of scalars has no object to close.
      assert.equal(schema["unevaluatedProperties"], composed.some(validatesObject) ? false : undefined, name);
    } else if (properties > 0) {
      assert.equal(schema["additionalProperties"], false, name);
    }
  }
});

/** The first place a schema graph lets arbitrary JSON through, or null. */
function openSpot(node: unknown, schemaName: string, trail: string, seen: Set<string>): string | null {
  if (node === false) return null;
  if (!isRecord(node)) return `${trail}: unconstrained`;
  const ref = node["$ref"];
  if (typeof ref === "string") {
    const local = ref.startsWith("#/$defs/");
    const target = local ? schemaName : ref.replace(/\.schema\.json$/, "");
    const key = `${target}:${ref}`;
    if (seen.has(key)) return null;
    seen.add(key);
    const root = schemas.get(target);
    const resolved = local ? (root?.["$defs"] as JsonRecord | undefined)?.[ref.slice("#/$defs/".length)] : root;
    return openSpot(resolved, target, `${trail} -> ${ref}`, seen);
  }
  const constraining = ["type", "const", "enum", "not", "pattern", "properties", "items", ...COMPOSITION];
  if (!constraining.some((key) => node[key] !== undefined)) return `${trail}: unconstrained`;
  if (node["additionalProperties"] === true || node["unevaluatedProperties"] === true) return `${trail}: open object`;
  const bare = branches(node).length === 0;
  if (node["type"] === "object" && bare && node["properties"] === undefined && node["additionalProperties"] === undefined && node["unevaluatedProperties"] === undefined) {
    return `${trail}: object of any shape`;
  }
  if (node["type"] === "array" && bare && node["items"] === undefined && node["prefixItems"] === undefined) return `${trail}: array of anything`;
  const children: Array<[string, unknown]> = [
    ...branches(node).map((child, index): [string, unknown] => [`|${String(index)}`, child]),
    ...Object.entries(isRecord(node["properties"]) ? node["properties"] : {}),
    ...["items", "additionalProperties", "unevaluatedProperties"].flatMap((key): Array<[string, unknown]> =>
      isRecord(node[key]) ? [[key, node[key]]] : []),
  ];
  for (const [step, child] of children) {
    const problem = openSpot(child, schemaName, `${trail}.${step}`, seen);
    if (problem !== null) return problem;
  }
  return null;
}

test("room, command, live-frame and workroom reply carriers admit no arbitrary JSON", () => {
  const manifest = readJson<ProtocolManifest>(path.join(GENERATED_DIR, "protocol-manifest.json"));
  const workroom = manifest.channels.find((channel) => channel.topic === "workroom:*");
  assert.ok(workroom?.join?.reply);
  const carriers = new Set([
    "room-event",
    "run-command-frame-payload",
    "room-state-updated",
    "workroom-live-frame",
    workroom.join.reply,
    ...Object.values(workroom.inbound_replies ?? {}),
    ...workroom.replies.flatMap((reply) => reply.schema ?? []),
  ]);
  for (const name of carriers) assert.equal(openSpot(schemas.get(name), name, name, new Set()), null);
});
