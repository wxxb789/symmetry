import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import { loadGeneratedSchemas } from "./lib/ajv.ts";
import { SPEC_DIR, isRecord, schemaNameForModel } from "./lib/contracts.ts";

const schemas = loadGeneratedSchemas();
const specSources = (fs.readdirSync(SPEC_DIR, { recursive: true }) as string[])
  .filter((file) => file.endsWith(".tsp"))
  .map((file) => fs.readFileSync(path.join(SPEC_DIR, file), "utf8"));

/** Every value of every property named `name`, anywhere in a schema. */
function propertySchemas(node: unknown, visit: (name: string, schema: unknown) => void): void {
  if (Array.isArray(node)) return node.forEach((entry) => propertySchemas(entry, visit));
  if (!isRecord(node)) return;
  if (isRecord(node["properties"])) for (const [name, schema] of Object.entries(node["properties"])) visit(name, schema);
  Object.values(node).forEach((child) => propertySchemas(child, visit));
}

const literals = (node: unknown): string[] => {
  if (Array.isArray(node)) return node.flatMap(literals);
  if (!isRecord(node)) return [];
  return typeof node["const"] === "string" ? [node["const"]] : Object.values(node).flatMap(literals);
};

test("one StopProof model is the only stop proof: closed, four required fields, wait_stopped literally true", () => {
  const declared = specSources.flatMap((source) => [...source.matchAll(/^\s*model\s+(\w*StopProof)\b/gm)].map((match) => match[1]));
  assert.deepEqual(declared, ["StopProof"]);
  const proof = schemas.get("stop-proof");
  const fields = ["claim_id", "os_mechanism", "run_id", "wait_stopped"];
  assert.deepEqual(Object.keys(proof?.["properties"] as object).sort(), fields);
  assert.deepEqual([...(proof?.["required"] as string[])].sort(), fields);
  assert.equal(proof?.["additionalProperties"], false);
  assert.equal((proof?.["properties"] as Record<string, { const?: unknown }>)["wait_stopped"]?.const, true);
});

test("run authority on the wire is claim_id: fenced bodies require it and no incarnation field exists", () => {
  const fenced = specSources.flatMap((source) =>
    [...source.matchAll(/^model (\w+) \{\r?\n\s*\.\.\.RunFenceFields;/gm)].map((match) => schemaNameForModel(match[1]!)),
  );
  assert.ok(fenced.length >= 10, fenced.join());
  for (const name of fenced) assert.ok((schemas.get(name)?.["required"] as string[] | undefined)?.includes("claim_id"), name);

  const forbidden = new Set(["launch_id", "receipt_id", "runtime_epoch", "owner_session_id", "generation"]);
  const found: string[] = [];
  for (const [name, schema] of schemas) propertySchemas(schema, (property) => forbidden.has(property) && found.push(`${name}.${property}`));
  assert.deepEqual(found, []);
});

test("steer outcomes are a closed set and the command ack settles no steer", () => {
  const outcomes = new Set<string>();
  for (const [name, schema] of schemas) {
    if (!name.includes("steer")) continue;
    propertySchemas(schema, (property, value) => {
      if (["status", "settled", "outcome"].includes(property)) literals(value).forEach((literal) => outcomes.add(literal));
    });
  }
  assert.deepEqual([...outcomes].sort(), ["applied", "not_applied_proven", "unknown"]);
  const ack = schemas.get("run-command-ack");
  assert.deepEqual(Object.keys(ack?.["properties"] as object).sort(), ["claim_id", "command_id", "command_seq", "outcome", "run_id"]);
  assert.ok(!literals(ack).includes("not_applied_proven"));
});
