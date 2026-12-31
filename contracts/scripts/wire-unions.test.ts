import assert from "node:assert/strict";
import path from "node:path";
import { test } from "bun:test";
import { loadGeneratedSchemas } from "./lib/ajv.ts";
import { GENERATED_DIR, isRecord, readJson, type JsonRecord } from "./lib/contracts.ts";
import type { ProtocolManifest } from "./lib/manifest.ts";

const schemas = loadGeneratedSchemas();

/** `kind` -> payload model for each branch of a discriminated union. */
function discriminants(name: string): Array<[string, string]> {
  const root = schemas.get(name);
  const defs = root?.["$defs"] as Record<string, { properties: Record<string, JsonRecord> }>;
  return (root?.["anyOf"] as Array<{ $ref: string }>).map(({ $ref }) => {
    const { kind, payload } = defs[$ref.slice("#/$defs/".length)]!.properties;
    return [kind!["const"] as string, payload!["$ref"] as string];
  });
}

test("each RoomEvent and run command kind selects its own payload model", () => {
  const unions: Record<string, string[]> = {
    "room-event": [
      "approval_state", "contract_updated", "driver_changed", "held_draft", "message", "plan_updated",
      "redaction_applied", "relay_state", "switch_receipt", "system_notice", "thread_summary",
    ],
    "run-command-frame-payload": ["abort", "approve_tool", "steer"],
  };
  for (const [name, kinds] of Object.entries(unions)) {
    const branches = discriminants(name);
    assert.deepEqual(branches.map(([kind]) => kind).sort(), kinds, name);
    assert.equal(new Set(branches.map(([, payload]) => payload)).size, kinds.length, name);
  }
});

test("every workroom inbound event binds exactly one reply model", () => {
  const manifest = readJson<ProtocolManifest>(path.join(GENERATED_DIR, "protocol-manifest.json"));
  const workroom = manifest.channels.find((channel) => channel.topic === "workroom:*");
  assert.ok(workroom);
  const replies = workroom.inbound_replies ?? {};
  assert.deepEqual(Object.keys(replies).sort(), workroom.inbound.map((entry) => entry.event).sort());
  for (const [event, name] of Object.entries(replies)) assert.ok(schemas.has(name), `${event}: ${name}`);
});

test("each live frame event has one shape, declared once", () => {
  const frames: Array<{ schema: string; event: string; shape: string }> = [];
  const visit = (node: unknown, schema: string): void => {
    if (Array.isArray(node)) return node.forEach((entry) => visit(entry, schema));
    if (!isRecord(node)) return;
    const properties = node["properties"];
    if (isRecord(properties) && isRecord(properties["event"]) && typeof properties["event"]["const"] === "string" && properties["payload"]) {
      const event = properties["event"]["const"];
      frames.push({ schema, event, shape: JSON.stringify([event, Object.keys(properties).sort(), node["required"], properties["payload"]]) });
    }
    Object.values(node).forEach((child) => visit(child, schema));
  };
  for (const [name, schema] of schemas) visit(schema, name);
  assert.deepEqual(
    frames.filter((frame) => frame.schema === "workroom-live-frame").map((frame) => frame.event).sort(),
    ["room:event", "room:state_updated", "run:command", "run:token_delta", "run:turn_ended", "run:turn_started"],
  );
  assert.equal(new Set(frames.map((frame) => frame.shape)).size, frames.length);
});
