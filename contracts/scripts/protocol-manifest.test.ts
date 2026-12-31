import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import { PROTOCOL_VERSION } from "../ts/generated/errors.ts";
import { compileAjv, loadGeneratedSchemas } from "./lib/ajv.ts";
import { GENERATED_DIR, GENERATED_GO_DIR, MAIN_SPEC, isRecord, readJson } from "./lib/contracts.ts";
import type { ErrorCatalogArtifact } from "./lib/errors.ts";
import type { ProtocolManifest } from "./lib/manifest.ts";

const schemas = loadGeneratedSchemas();
const manifest = readJson<ProtocolManifest>(path.join(GENERATED_DIR, "protocol-manifest.json"));
const errors = readJson<ErrorCatalogArtifact>(path.join(GENERATED_DIR, "errors.json"));

const enumOf = (name: string): string[] => {
  const schema = schemas.get(name);
  const options = (schema?.["anyOf"] ?? schema?.["oneOf"]) as Array<{ const: string }> | undefined;
  return (schema?.["enum"] as string[] | undefined) ?? options?.map((option) => option.const) ?? [];
};

test("every HTTP operation is unique and fully described", () => {
  assert.ok(manifest.http.length > 0);
  const routes = manifest.http.map((operation) => `${operation.method} ${operation.path}`);
  assert.equal(new Set(routes).size, routes.length);
  for (const operation of manifest.http) {
    for (const field of ["operation_id", "producer", "credential", "idempotency"] as const) {
      assert.ok(operation[field], `${operation.method} ${operation.path} has no ${field}`);
    }
    assert.ok(operation.body_cap_bytes >= 0, operation.operation_id);
  }
});

test("there are exactly the fleet, session and workroom channels, each bounded and controllable", () => {
  assert.deepEqual(manifest.channels.map((channel) => channel.topic).sort(), ["fleet:*", "session:*", "workroom:*"]);
  for (const channel of manifest.channels) {
    assert.ok(channel.inbound.length + channel.outbound.length > 0, channel.topic);
    assert.ok(channel.body_cap_bytes > 0, channel.topic);
    assert.ok(channel.control_events.length > 0, channel.topic);
    for (const control of channel.control_events) assert.ok(control.event && control.value, channel.topic);
  }
});

test("every schema the manifest names was generated", () => {
  const named = [
    ...manifest.shared_schemas,
    ...manifest.http.flatMap((operation) => [
      operation.request_schema,
      operation.response?.schema,
      ...operation.responses.map((response) => response.schema),
      ...operation.parameters.map((parameter) => parameter.schema),
    ]),
    ...manifest.channels.flatMap((channel) => [
      channel.join?.request,
      channel.join?.reply,
      ...[...channel.inbound, ...channel.outbound, ...channel.replies].map((event) => event.schema),
      ...Object.values(channel.inbound_replies ?? {}),
    ]),
  ];
  assert.deepEqual(named.filter((name) => typeof name === "string" && !schemas.has(name)), []);
});

test("spec, manifest, error catalog, OpenAPI, TypeScript and Go carry one protocol version", () => {
  const version = /title: "Symmetry v2 Protocol",\s*version: "([^"]+)"/.exec(fs.readFileSync(MAIN_SPEC, "utf8"))?.[1];
  assert.ok(version);
  const openapi = readJson<Record<string, unknown>>(path.join(GENERATED_DIR, "openapi.json"));
  const go = /const ProtocolVersion = "([^"]+)"/.exec(fs.readFileSync(path.join(GENERATED_GO_DIR, "protocol.gen.go"), "utf8"))?.[1];
  assert.deepEqual(
    [manifest.protocol_version, errors.protocol_version, isRecord(openapi["info"]) && openapi["info"]["version"], PROTOCOL_VERSION, go],
    Array(5).fill(version),
  );
  const validate = compileAjv(new Map([["protocol-version", schemas.get("protocol-version")!]])).get("protocol-version")!;
  assert.equal(validate(version), true);
  assert.equal(validate("2.0"), false);
});

test("the error catalog covers exactly the ErrorCode enum with known retry dispositions", () => {
  const codes = enumOf("error-code");
  const dispositions = enumOf("retry-disposition");
  assert.ok(codes.length > 0 && dispositions.length > 0);
  assert.deepEqual(errors.retry_dispositions, dispositions);
  assert.deepEqual(Object.keys(errors.codes).sort(), [...codes].sort());
  for (const [code, disposition] of Object.entries(errors.codes)) assert.ok(dispositions.includes(disposition), code);
});
