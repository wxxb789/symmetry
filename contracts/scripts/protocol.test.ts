import fs from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import { Ajv2020 } from "ajv/dist/2020.js";
import addFormats from "ajv-formats";
import * as v from "valibot";
import {
  GENERATED_DIR,
  GENERATED_SCHEMA_DIR,
  ROOT_DIR,
  isRecord,
  listJsonFiles,
  readJson,
  type JsonRecord,
} from "./lib/contracts.ts";
import { scanWireJson } from "../ts/wire-json.ts";
import { validators } from "../ts/generated/validators/index.ts";

const ID_BASE = "https://symmetry.dev/contracts/generated/schemas";
const FIXTURES = path.join(ROOT_DIR, "contracts", "fixtures");
const SCHEMA_FIXTURES = path.join(FIXTURES, "schema");

interface Manifest {
  protocol_version: string;
  http: Array<{
    method: string;
    path: string;
    operation_id: string;
    producer: string;
    credential: string;
    idempotency: string;
    body_cap_bytes: number;
    request_schema: string | null;
    response: { status: number; schema: string | null } | null;
  }>;
  channels: Array<{
    topic: string;
    producer: string;
    credential: string;
    idempotency: string;
    join: { request: string | null; reply: string | null } | null;
    inbound: Array<{ event: string; schema: string | null }>;
    outbound: Array<{ event: string; schema: string | null }>;
    replies: Array<{ event: string; schema: string | null }>;
  }>;
  shared_schemas: string[];
}

interface ErrorCatalog {
  protocol_version: string;
  schema: string;
  retry_dispositions: string[];
  codes: Record<string, string>;
}

const manifest = readJson<Manifest>(path.join(GENERATED_DIR, "protocol-manifest.json"));
const errors = readJson<ErrorCatalog>(path.join(GENERATED_DIR, "errors.json"));

const schemas = new Map<string, JsonRecord>();
for (const file of listJsonFiles(GENERATED_SCHEMA_DIR)) {
  schemas.set(path.basename(file, ".schema.json"), readJson<JsonRecord>(file));
}

const ajv = new Ajv2020({ strict: false, allErrors: false });
(addFormats as unknown as (instance: Ajv2020) => void)(ajv);
for (const [name, schema] of schemas) ajv.addSchema(schema, `${ID_BASE}/${name}.schema.json`);
const ajvValidators = new Map<string, (data: unknown) => boolean>();
for (const name of schemas.keys()) {
  const validate = ajv.compile({ $ref: `${ID_BASE}/${name}.schema.json` });
  ajvValidators.set(name, (data) => validate(data) === true);
}

const fixtureFiles = (name: string, bucket: "valid" | "invalid"): string[] => {
  const directory = path.join(SCHEMA_FIXTURES, name, bucket);
  return fs.existsSync(directory)
    ? fs.readdirSync(directory).filter((entry) => entry.endsWith(".json")).sort()
    : [];
};

const expectedRawCode = (file: string): string => {
  const name = path.basename(file);
  if (name.startsWith("duplicate-key")) return "duplicate_key";
  if (name.startsWith("invalid-utf8")) return "invalid_utf8";
  if (name.startsWith("lone-") || name.startsWith("malformed-surrogate")) return "invalid_utf8";
  if (name.startsWith("unsafe-")) return "unsafe_integer";
  if (name.startsWith("trailing-garbage")) return "trailing_data";
  if (name.startsWith("oversized")) return "payload_too_large";
  return "invalid_json";
};

test("protocol manifest is closed and fully populated", () => {
  if (manifest.protocol_version !== "2.0.0") throw new Error(`protocol_version ${manifest.protocol_version}`);
  if (manifest.http.length === 0) throw new Error("manifest has no HTTP operations");
  const seen = new Set<string>();
  for (const operation of manifest.http) {
    const key = `${operation.method} ${operation.path}`;
    if (seen.has(key)) throw new Error(`duplicate operation ${key}`);
    seen.add(key);
    if (operation.operation_id.length === 0) throw new Error(`${key} has no operation_id`);
    if (operation.producer.length === 0) throw new Error(`${key} has no producer`);
    if (operation.credential.length === 0) throw new Error(`${key} has no credential`);
    if (operation.idempotency.length === 0) throw new Error(`${key} has no idempotency`);
    if (operation.body_cap_bytes < 0) throw new Error(`${key} has a negative body cap`);
  }
  if (manifest.channels.length !== 3) throw new Error("expected workroom, fleet and session channels");
  for (const channel of manifest.channels) {
    if (channel.topic.length === 0) throw new Error("channel has no topic");
    if (channel.inbound.length + channel.outbound.length === 0) throw new Error(`${channel.topic} declares no events`);
  }
  for (const channel of manifest.channels) {
    for (const event of [...channel.inbound, ...channel.outbound, ...channel.replies]) {
      if (event.schema !== null && !schemas.has(event.schema)) throw new Error(`${channel.topic}:${event.event} references ${event.schema}`);
    }
  }
});

test("every manifest schema is exported and closed", () => {
  for (const name of manifest.shared_schemas) {
    const schema = schemas.get(name);
    if (schema === undefined) throw new Error(`manifest schema ${name} is not exported`);
    if (schema["$schema"] !== "https://json-schema.org/draft/2020-12/schema") {
      throw new Error(`${name} is not Draft 2020-12`);
    }
    if (typeof schema["$id"] !== "string" || !schema["$id"].endsWith(`/${name}.schema.json`)) {
      throw new Error(`${name} has a non-canonical $id`);
    }
    const rootComposed = schema["allOf"] !== undefined || schema["oneOf"] !== undefined || schema["anyOf"] !== undefined;
    const rootProperties = isRecord(schema["properties"]) && Object.keys(schema["properties"]).length > 0;
    if (rootComposed && schema["unevaluatedProperties"] !== false) {
      throw new Error(`${name} is composed but not unevaluatedProperties:false`);
    }
    if (!rootComposed && rootProperties && schema["additionalProperties"] !== false) {
      throw new Error(`${name} is a flat object but not additionalProperties:false`);
    }
  }
});

test("every exported schema has positive and negative fixtures", () => {
  for (const name of schemas.keys()) {
    const valid = fixtureFiles(name, "valid");
    const invalid = fixtureFiles(name, "invalid");
    if (valid.length === 0) throw new Error(`${name} has no positive fixture`);
    if (invalid.length === 0) throw new Error(`${name} has no negative fixture`);
    if (!invalid.includes("__unexpected.json")) throw new Error(`${name} has no __unexpected closure fixture`);
    const closure = JSON.parse(fs.readFileSync(path.join(SCHEMA_FIXTURES, name, "invalid", "__unexpected.json"), "utf8")) as unknown;
    const validate = ajvValidators.get(name);
    if (validate === undefined) throw new Error(`${name} has no Ajv validator`);
    if (validate(closure)) throw new Error(`${name} accepted its __unexpected closure fixture`);
  }
});

test("Ajv2020 + ajv-formats classifies every fixture as declared", () => {
  let checked = 0;
  for (const [name, validate] of ajvValidators) {
    for (const bucket of ["valid", "invalid"] as const) {
      for (const entry of fixtureFiles(name, bucket)) {
        const data: unknown = JSON.parse(fs.readFileSync(path.join(SCHEMA_FIXTURES, name, bucket, entry), "utf8"));
        const accepted = validate(data);
        checked += 1;
        if (accepted !== (bucket === "valid")) throw new Error(`${name}/${bucket}/${entry}: verdict ${String(accepted)}`);
      }
    }
  }
  if (checked < 300) throw new Error(`expected at least 300 schema fixtures, found ${String(checked)}`);
});

test("compile-time valibot validators classify identically to Ajv2020", () => {
  let checked = 0;
  for (const [name, validate] of ajvValidators) {
    const validator = validators[name as keyof typeof validators];
    if (validator === undefined) throw new Error(`${name} has no generated valibot validator`);
    for (const bucket of ["valid", "invalid"] as const) {
      for (const entry of fixtureFiles(name, bucket)) {
        const text = fs.readFileSync(path.join(SCHEMA_FIXTURES, name, bucket, entry), "utf8");
        const data: unknown = JSON.parse(text);
        const ajvVerdict = validate(data);
        const valibotVerdict = v.safeParse(validator, data).success;
        checked += 1;
        if (ajvVerdict !== valibotVerdict) {
          throw new Error(`${name}/${bucket}/${entry}: ajv=${String(ajvVerdict)} valibot=${String(valibotVerdict)}`);
        }
      }
    }
  }
  if (checked < 300) throw new Error(`expected at least 300 parity checks, found ${String(checked)}`);
});

test("raw wire corpus verdicts are identical to the declared policy", () => {
  const directory = path.join(FIXTURES, "raw");
  let checked = 0;
  for (const bucket of ["valid", "invalid"] as const) {
    const bucketDir = path.join(directory, bucket);
    for (const entry of fs.readdirSync(bucketDir).filter((file) => file.endsWith(".json")).sort()) {
      const result = scanWireJson(fs.readFileSync(path.join(bucketDir, entry)));
      checked += 1;
      if (bucket === "valid") {
        if (!result.ok) throw new Error(`${entry}: expected valid, got ${result.code}`);
      } else if (result.ok) {
        throw new Error(`${entry}: expected rejection`);
      } else if (result.code !== expectedRawCode(entry)) {
        throw new Error(`${entry}: expected ${expectedRawCode(entry)}, got ${result.code}`);
      }
    }
  }
  if (checked < 8) throw new Error(`expected at least 8 raw fixtures, found ${String(checked)}`);
});

test("error catalog covers every ErrorCode with a retry disposition", () => {
  const errorCodeSchema = schemas.get("error-code");
  const retrySchema = schemas.get("retry-disposition");
  if (errorCodeSchema === undefined || retrySchema === undefined) throw new Error("error catalog schemas are missing");
  const values = (schema: JsonRecord): string[] => {
    const enumValues = schema["enum"];
    if (Array.isArray(enumValues)) return enumValues.filter((value): value is string => typeof value === "string");
    const options = schema["anyOf"] ?? schema["oneOf"];
    return Array.isArray(options)
      ? options.flatMap((entry) => (isRecord(entry) && typeof entry["const"] === "string" ? [entry["const"]] : []))
      : [];
  };
  const codes = values(errorCodeSchema);
  const dispositions = values(retrySchema);
  if (codes.length === 0 || dispositions.length === 0) throw new Error("error enums are empty");
  if (errors.protocol_version !== manifest.protocol_version) throw new Error("error catalog protocol_version drift");
  if (JSON.stringify(errors.retry_dispositions) !== JSON.stringify(dispositions)) {
    throw new Error("error catalog retry dispositions drift");
  }
  for (const code of codes) {
    if (!Object.hasOwn(errors.codes, code)) throw new Error(`error catalog is missing ${code}`);
    if (!dispositions.includes(errors.codes[code] ?? "")) throw new Error(`error catalog has an unknown disposition for ${code}`);
  }
  for (const code of Object.keys(errors.codes)) {
    if (!codes.includes(code)) throw new Error(`error catalog has an unknown code ${code}`);
  }
});
