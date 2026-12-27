import fs from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import * as v from "valibot";
import { compileAjv, loadGeneratedSchemas } from "./lib/ajv.ts";
import { validatesObject } from "./lib/normalize.ts";
import {
  GENERATED_DIR,
  ROOT_DIR,
  isRecord,
  readJson,
  type JsonRecord,
} from "./lib/contracts.ts";
import { scanWireJson } from "../ts/wire-json.ts";
import { expectedRawCode } from "../ts/schemas.ts";
import { validators } from "../ts/generated/validators/index.ts";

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
    body_cap_bytes: number;
    join: { request: string | null; reply: string | null } | null;
    inbound: Array<{ event: string; schema: string | null }>;
    inbound_replies?: Record<string, string>;
    outbound: Array<{ event: string; schema: string | null }>;
    replies: Array<{ event: string; schema: string | null }>;
    control_events: Array<{ event: string; value: string }>;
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

const schemas = loadGeneratedSchemas();
const ajvValidators = compileAjv(schemas);

const refName = (ref: string): string => {
  const base = ref.split("/").pop() ?? "";
  if (base.endsWith(".schema.json")) return base.slice(0, -".schema.json".length);
  return base;
};

const resolveRef = (ref: string, currentSchema: string): { schema: unknown; name: string } => {
  const name = refName(ref);
  if (ref.startsWith("#/$defs/")) {
    const root = schemas.get(currentSchema);
    const defs = isRecord(root) && isRecord(root["$defs"]) ? root["$defs"] : {};
    return { schema: defs[name], name: currentSchema };
  }
  return { schema: schemas.get(name), name };
};

const acceptsArbitraryJson = (node: unknown, currentSchema: string, seen = new Set<string>()): string | null => {
  if (node === true || node === undefined) return "open schema";
  if (node === false) return null;
  if (!isRecord(node)) return "non-schema";
  if (typeof node["$ref"] === "string") {
    const key = `${currentSchema}:${node["$ref"]}`;
    if (seen.has(key)) return null;
    seen.add(key);
    const target = resolveRef(node["$ref"], currentSchema);
    return acceptsArbitraryJson(target.schema, target.name, seen);
  }
  const keys = Object.keys(node).filter((key) => !["$schema", "$id", "title", "description", "$comment"].includes(key));
  if (keys.length === 0) return "empty schema";
  const composition = ["anyOf", "oneOf", "allOf"].flatMap((key) =>
    Array.isArray(node[key]) ? (node[key] as unknown[]) : [],
  );
  if (composition.length > 0) {
    for (const branch of composition) {
      const problem = acceptsArbitraryJson(branch, currentSchema, new Set(seen));
      if (problem !== null) return problem;
    }
  }
  if (isRecord(node["$defs"])) {
    for (const def of Object.values(node["$defs"])) {
      const problem = acceptsArbitraryJson(def, currentSchema, new Set(seen));
      if (problem !== null) return problem;
    }
  }
  if (isRecord(node["properties"])) {
    for (const property of Object.values(node["properties"])) {
      const problem = acceptsArbitraryJson(property, currentSchema, new Set(seen));
      if (problem !== null) return problem;
    }
  }
  if (node["items"] !== undefined) {
    const problem = acceptsArbitraryJson(node["items"], currentSchema, new Set(seen));
    if (problem !== null) return problem;
  }
  if (node["additionalProperties"] === true || node["unevaluatedProperties"] === true) {
    return "additionalProperties:true";
  }
  for (const key of ["additionalProperties", "unevaluatedProperties"]) {
    if (isRecord(node[key])) {
      const problem = acceptsArbitraryJson(node[key], currentSchema, new Set(seen));
      if (problem !== null) return `${key}:${problem}`;
    }
  }
  const type = node["type"];
  const typed =
    type !== undefined ||
    node["const"] !== undefined ||
    Array.isArray(node["enum"]) ||
    node["not"] !== undefined ||
    node["pattern"] !== undefined ||
    node["const"] !== undefined;
  if (!typed && composition.length === 0 && node["properties"] === undefined && node["items"] === undefined) {
    return "unconstrained schema";
  }
  return null;
};

const branchModels = (schemaName: string): Array<{ kind: string; payloadRef: string; branch: JsonRecord }> => {
  const root = schemas.get(schemaName);
  if (!isRecord(root)) throw new Error(`missing schema ${schemaName}`);
  const branches = ["anyOf", "oneOf"].flatMap((key) => (Array.isArray(root[key]) ? (root[key] as unknown[]) : []));
  if (branches.length === 0) throw new Error(`${schemaName} is not a union`);
  return branches.map((entry) => {
    if (!isRecord(entry) || typeof entry["$ref"] !== "string") {
      throw new Error(`${schemaName} branch is not a ref`);
    }
    const resolved = resolveRef(entry["$ref"], schemaName);
    if (!isRecord(resolved.schema)) throw new Error(`${schemaName} branch ${resolved.name} is missing`);
    const properties = resolved.schema["properties"];
    if (!isRecord(properties)) throw new Error(`${schemaName} branch ${resolved.name} has no properties`);
    const kindNode = properties["kind"];
    const payloadNode = properties["payload"];
    if (!isRecord(kindNode) || typeof kindNode["const"] !== "string") {
      throw new Error(`${schemaName} branch ${resolved.name} has no kind const`);
    }
    if (!isRecord(payloadNode) || typeof payloadNode["$ref"] !== "string") {
      throw new Error(`${schemaName} branch ${resolved.name} has no payload ref`);
    }
    return { kind: kindNode["const"], payloadRef: refName(payloadNode["$ref"]), branch: resolved.schema };
  });
};

const findFrameShapes = (): Array<{ schema: string; event: string; payload: string; shape: string }> => {
  const found: Array<{ schema: string; event: string; payload: string; shape: string }> = [];
  const visit = (node: unknown, schemaName: string, path: string): void => {
    if (Array.isArray(node)) {
      node.forEach((entry, index) => visit(entry, schemaName, `${path}/${String(index)}`));
      return;
    }
    if (!isRecord(node)) return;
    const properties = node["properties"];
    if (isRecord(properties) && isRecord(properties["event"]) && typeof properties["event"]["const"] === "string" && properties["payload"] !== undefined) {
      const payloadNode = properties["payload"];
      const payload = isRecord(payloadNode) && typeof payloadNode["$ref"] === "string" ? refName(payloadNode["$ref"]) : "inline";
      const shape = JSON.stringify({ properties: Object.keys(properties).sort(), required: node["required"], event: properties["event"]["const"], payload });
      found.push({ schema: schemaName, event: properties["event"]["const"], payload, shape });
    }
    for (const [key, value] of Object.entries(node)) visit(value, schemaName, `${path}/${key}`);
  };
  for (const [name, schema] of schemas) visit(schema, name, name);
  return found;
};

const fixtureFiles = (name: string, bucket: "valid" | "invalid"): string[] => {
  const directory = path.join(SCHEMA_FIXTURES, name, bucket);
  return fs.existsSync(directory)
    ? fs.readdirSync(directory).filter((entry) => entry.endsWith(".json")).sort()
    : [];
};

test("protocol manifest is closed and fully populated", () => {
  if (manifest.protocol_version !== "2.2.0") throw new Error(`protocol_version ${manifest.protocol_version}`);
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
    if (channel.body_cap_bytes <= 0) throw new Error(`${channel.topic} has no positive body_cap_bytes`);
    if (channel.control_events.length === 0) throw new Error(`${channel.topic} declares no control events`);
    for (const control of channel.control_events) {
      if (control.event.length === 0 || control.value.length === 0) {
        throw new Error(`${channel.topic} control event ${control.event} has an empty value`);
      }
    }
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
    const branches = ["allOf", "oneOf", "anyOf"].flatMap((key) => (Array.isArray(schema[key]) ? (schema[key] as unknown[]) : []));
    const rootComposed = branches.length > 0;
    const rootProperties = isRecord(schema["properties"]) && Object.keys(schema["properties"]).length > 0;
    if (rootComposed && branches.some(validatesObject) && schema["unevaluatedProperties"] !== false) {
      throw new Error(`${name} is composed but not unevaluatedProperties:false`);
    }
    if (rootComposed && !branches.some(validatesObject) && schema["unevaluatedProperties"] !== undefined) {
      throw new Error(`${name} is a scalar union but carries unevaluatedProperties`);
    }
    if (!rootComposed && rootProperties && schema["additionalProperties"] !== false) {
      throw new Error(`${name} is a flat object but not additionalProperties:false`);
    }
  }
});

test("the generated protocol-version pattern accepts the emitted protocol_version", () => {
  const validate = ajvValidators.get("protocol-version");
  if (validate === undefined) throw new Error("no protocol-version validator");
  if (!validate(manifest.protocol_version)) throw new Error(`protocol-version rejects the emitted ${manifest.protocol_version}`);
  if (!validate(errors.protocol_version)) throw new Error(`protocol-version rejects errors.json ${errors.protocol_version}`);
  if (validate("2.0")) throw new Error("protocol-version accepts a two-part version");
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
        continue;
      }
      if (result.ok) throw new Error(`${entry}: expected rejection`);
      const expected = expectedRawCode(entry);
      if (result.code !== expected) throw new Error(`${entry}: expected ${expected}, got ${result.code}`);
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

const workroomChannel = manifest.channels.find((channel) => channel.topic === "workroom:*");
if (workroomChannel === undefined) throw new Error("workroom channel missing from manifest");

test("typed carrier closure accepts no arbitrary JSON", () => {
  const replySchemas = new Set<string>();
  const joinReply = workroomChannel.join?.reply;
  if (joinReply != null) replySchemas.add(joinReply);
  for (const schema of Object.values(workroomChannel.inbound_replies ?? {})) replySchemas.add(schema);
  for (const event of workroomChannel.replies) if (event.schema !== null) replySchemas.add(event.schema);
  const roots = [
    "room-event",
    "run-command",
    "run-command-frame-payload",
    "room-state-updated",
    "workroom-live-frame",
    ...replySchemas,
  ];
  for (const root of roots) {
    const schema = schemas.get(root);
    if (schema === undefined) throw new Error(`missing closure root ${root}`);
    const problem = acceptsArbitraryJson(schema, root);
    if (problem !== null) throw new Error(`${root} closure accepts arbitrary JSON: ${problem}`);
  }
});

test("room event and run command unions select exactly one payload model per kind", () => {
  const roomKinds = [
    "message", "held_draft", "redaction_applied", "thread_summary", "plan_updated",
    "contract_updated", "driver_changed", "relay_state", "switch_receipt", "approval_state", "system_notice",
  ];
  const roomBranches = branchModels("room-event");
  if (roomBranches.length !== roomKinds.length) throw new Error(`expected ${String(roomKinds.length)} room event branches`);
  const roomByKind = new Map<string, string>();
  for (const entry of roomBranches) {
    if (roomByKind.has(entry.kind)) throw new Error(`RoomEvent kind ${entry.kind} appears twice`);
    roomByKind.set(entry.kind, entry.payloadRef);
  }
  if (JSON.stringify([...roomByKind.keys()].sort()) !== JSON.stringify([...roomKinds].sort())) {
    throw new Error(`RoomEvent kinds mismatch: ${JSON.stringify([...roomByKind.keys()])}`);
  }
  if (new Set(roomByKind.values()).size !== roomKinds.length) throw new Error("RoomEvent payload models are not distinct");

  for (const unionName of ["run-command", "run-command-frame-payload"]) {
    const branches = branchModels(unionName);
    if (branches.length !== 3) throw new Error(`${unionName} must have 3 branches`);
    const byKind = new Map<string, string>();
    for (const entry of branches) {
      if (byKind.has(entry.kind)) throw new Error(`${unionName} kind ${entry.kind} appears twice`);
      byKind.set(entry.kind, entry.payloadRef);
    }
    if (JSON.stringify([...byKind.keys()].sort()) !== JSON.stringify(["abort", "approve_tool", "steer"])) {
      throw new Error(`${unionName} kinds mismatch`);
    }
    if (new Set(byKind.values()).size !== 3) throw new Error(`${unionName} payload models are not distinct`);
    const expected = new Map(branchModels("run-command").map((entry) => [entry.kind, entry.payloadRef]));
    for (const [kind, payloadRef] of byKind) {
      if (expected.get(kind) !== payloadRef) throw new Error(`${unionName} ${kind} payload model differs from RunCommand`);
    }
  }
});

test("workroom inbound events bind exactly one reply model and the untagged ok union is gone", () => {
  const inbound = workroomChannel.inbound.map((entry) => entry.event).sort();
  const replies = workroomChannel.inbound_replies ?? {};
  if (JSON.stringify(Object.keys(replies).sort()) !== JSON.stringify(inbound)) {
    throw new Error("workroom inbound_replies keys do not match inbound events");
  }
  for (const [event, schema] of Object.entries(replies)) {
    if (typeof schema !== "string" || schema.length === 0) throw new Error(`${event} has no reply model`);
    if (!schemas.has(schema)) throw new Error(`${event} reply model ${schema} is missing`);
  }
  if (schemas.has("workroom-ok-reply") || manifest.shared_schemas.includes("workroom-ok-reply")) {
    throw new Error("untagged WorkroomOkReply schema still exists");
  }
  if (fs.existsSync(path.join(ROOT_DIR, "contracts", "generated", "schemas", "workroom-ok-reply.schema.json"))) {
    throw new Error("generated workroom-ok-reply schema still exists");
  }
});

test("every workroom live frame has one unique shape model", () => {
  const frames = findFrameShapes();
  const workroomFrames = frames.filter((entry) => entry.schema === "workroom-live-frame");
  const expected = ["room:event", "room:command", "room:state_updated", "run:command", "run:token_delta", "run:turn_ended", "run:turn_started"];
  const events = workroomFrames.map((entry) => entry.event).sort();
  if (JSON.stringify(events) !== JSON.stringify(expected.filter((event) => event !== "room:command"))) {
    throw new Error(`workroom live frame events mismatch: ${JSON.stringify(events)}`);
  }
  const shapes = frames.map((entry) => entry.shape);
  if (new Set(shapes).size !== shapes.length) throw new Error("two generated schemas describe the same frame shape");
  if (workroomFrames.some((entry) => entry.event === "room:diff_updated")) {
    throw new Error("retired room:diff_updated frame is still declared");
  }
});

test("RunFence carries exactly the four fence fields and tuple order", () => {
  const fence = schemas.get("run-fence");
  if (!isRecord(fence) || !isRecord(fence["properties"])) throw new Error("run-fence schema missing");
  const fields = ["run_id", "claim_id", "lease_token", "instance_id"].sort();
  if (JSON.stringify(Object.keys(fence["properties"]).sort()) !== JSON.stringify(fields)) {
    throw new Error(`run-fence fields mismatch: ${JSON.stringify(Object.keys(fence["properties"]))}`);
  }
  const required = Array.isArray(fence["required"]) ? [...fence["required"]].sort() : [];
  if (JSON.stringify(required) !== JSON.stringify(fields)) throw new Error("run-fence required fields mismatch");
  const tuple = schemas.get("run-fence-tuple");
  const authority = isRecord(tuple) && isRecord(tuple["properties"]) ? tuple["properties"]["authority"] : null;
  const prefix = isRecord(authority) && Array.isArray(authority["prefixItems"]) ? authority["prefixItems"] : [];
  const kinds = prefix.map((entry) => {
    if (!isRecord(entry)) return "?";
    if (typeof entry["$ref"] === "string") return refName(entry["$ref"]) === "uuid" ? "uuid" : refName(entry["$ref"]);
    if (entry["type"] === "integer") return "integer";
    if (entry["type"] === "string") return entry["format"] === "uuid" || (typeof entry["pattern"] === "string" && entry["pattern"].includes("[0-9a-f]{8}-[0-9a-f]{4}")) ? "uuid" : "string";
    return "?";
  });
  if (JSON.stringify(kinds) !== JSON.stringify(["uuid", "uuid", "string", "uuid"])) {
    throw new Error(`run-fence tuple order mismatch: ${JSON.stringify(kinds)}`);
  }
});

test("one StopProof model with exact four-field shape is the only proof shape", () => {
  const specRoot = path.join(ROOT_DIR, "contracts", "spec");
  const declarations: string[] = [];
  const walk = (directory: string): void => {
    for (const entry of fs.readdirSync(directory, { withFileTypes: true })) {
      const full = path.join(directory, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.name.endsWith(".tsp")) {
        const source = fs.readFileSync(full, "utf8");
        for (const match of source.matchAll(/^\s*model\s+([A-Za-z0-9_]*StopProof)\b/gm)) {
          declarations.push(`${path.relative(ROOT_DIR, full)}:${match[1]}`);
        }
      }
    }
  };
  walk(specRoot);
  const normalized = declarations.map((entry) => entry.replaceAll("\\", "/"));
  if (JSON.stringify(normalized) !== JSON.stringify(["contracts/spec/primitives.tsp:StopProof"])) {
    throw new Error(`expected one StopProof declaration, found ${JSON.stringify(normalized)}`);
  }
  const proof = schemas.get("stop-proof");
  if (!isRecord(proof) || !isRecord(proof["properties"])) throw new Error("stop-proof schema missing");
  const fields = ["run_id", "claim_id", "os_mechanism", "wait_stopped"].sort();
  if (JSON.stringify(Object.keys(proof["properties"]).sort()) !== JSON.stringify(fields)) {
    throw new Error(`stop-proof fields mismatch: ${JSON.stringify(Object.keys(proof["properties"]))}`);
  }
  const required = Array.isArray(proof["required"]) ? [...proof["required"]].sort() : [];
  if (JSON.stringify(required) !== JSON.stringify(fields)) throw new Error("stop-proof required fields mismatch");
  if (proof["additionalProperties"] !== false) throw new Error("stop-proof must be closed");
  const waitStopped = (proof["properties"] as JsonRecord)["wait_stopped"];
  if (!isRecord(waitStopped) || waitStopped["const"] !== true) throw new Error("stop-proof wait_stopped must be literal true");
});

test("retired incarnation fields are absent from proofs and mutating schemas", () => {
  const retired: Record<string, true> = { launch_id: true, receipt_id: true, runtime_epoch: true, owner_session_id: true };
  const schemaRoot = path.join(GENERATED_DIR, "schemas");
  const forbidden: string[] = [];
  const visit = (node: unknown, schemaName: string, trail: string): void => {
    if (Array.isArray(node)) {
      node.forEach((entry, index) => visit(entry, schemaName, `${trail}/${String(index)}`));
      return;
    }
    if (!isRecord(node)) return;
    if (isRecord(node["properties"])) {
      for (const property of Object.keys(node["properties"])) {
        if (Object.hasOwn(retired, property)) forbidden.push(`${schemaName}:${trail}.${property}`);
        if (property === "generation" && schemaName !== "cutover-active-run-residual") {
          forbidden.push(`${schemaName}:${trail}.generation`);
        }
      }
    }
    for (const [key, value] of Object.entries(node)) visit(value, schemaName, `${trail}/${key}`);
  };
  for (const file of fs.readdirSync(schemaRoot).filter((entry) => entry.endsWith(".schema.json"))) {
    visit(readJson(path.join(schemaRoot, file)), file.slice(0, -".schema.json".length), "");
  }
  if (forbidden.length > 0) throw new Error(`retired wire fields remain: ${JSON.stringify(forbidden)}`);
});

test("steer outcome vocabulary is closed and RunCommandAck carries no steer settlement", () => {
  const allowed = new Set(["applied", "not_applied_proven", "unknown"]);
  const legacy = new Set(["held", "rejected", "superseded", "aborted", "receipt_unknown"]);
  const seen = new Set<string>();
  const literals = (node: unknown): string[] => {
    if (!isRecord(node)) return [];
    if (typeof node["const"] === "string") return [node["const"]];
    if (Array.isArray(node["enum"])) return node["enum"].filter((value): value is string => typeof value === "string");
    return ["anyOf", "oneOf"].flatMap((key) => (Array.isArray(node[key]) ? node[key].flatMap(literals) : []));
  };
  for (const [name, schema] of schemas) {
    if (!/steer/.test(name)) continue;
    const defs = isRecord(schema["$defs"]) ? Object.values(schema["$defs"]) : [];
    const objects = [schema, ...(isRecord(schema["properties"]) ? [schema] : []), ...defs.filter(isRecord)];
    for (const object of objects) {
      if (!isRecord(object) || !isRecord(object["properties"])) continue;
      for (const field of ["status", "settled", "outcome"]) {
        const values = literals(object["properties"][field]);
        if (values.length === 0) continue;
        for (const value of values) {
          if (legacy.has(value) || !allowed.has(value)) throw new Error(`${name}.${field} has non-closed steer outcome ${value}`);
          seen.add(value);
        }
      }
    }
  }
  if (JSON.stringify([...seen].sort()) !== JSON.stringify([...allowed].sort())) {
    throw new Error(`steer outcome vocabulary is ${JSON.stringify([...seen])}`);
  }
  const ack = schemas.get("run-command-ack");
  if (!isRecord(ack) || !isRecord(ack["properties"])) throw new Error("run-command-ack missing");
  for (const field of Object.keys(ack["properties"])) {
    if (field.includes("steer") || field === "applied_in_turn_id") {
      throw new Error(`RunCommandAck carries steer-only field ${field}`);
    }
  }
  if (literalPaths(ack).includes("not_applied_proven")) throw new Error("RunCommandAck declares a steer settlement");
});

function literalPaths(node: unknown): string[] {
  if (Array.isArray(node)) return node.flatMap(literalPaths);
  if (!isRecord(node)) return [];
  const values = typeof node["const"] === "string" ? [node["const"]] : Array.isArray(node["enum"]) ? node["enum"].filter((v): v is string => typeof v === "string") : [];
  return [...values, ...Object.values(node).flatMap(literalPaths)];
}

test("protocol version constants agree across manifest, errors, Go and TypeScript", () => {
  const ts = fs.readFileSync(path.join(ROOT_DIR, "contracts", "ts", "generated", "errors.ts"), "utf8");
  const go = fs.readFileSync(path.join(ROOT_DIR, "daemon", "internal", "contracts", "gen", "protocol.gen.go"), "utf8");
  const tsVersion = /export const PROTOCOL_VERSION = "([^"]+)"/.exec(ts)?.[1] ?? "";
  const goVersion = /const ProtocolVersion = "([^"]+)"/.exec(go)?.[1] ?? "";
  const openapi = readJson<JsonRecord>(path.join(GENERATED_DIR, "openapi.json"));
  const info = isRecord(openapi["info"]) ? openapi["info"] : {};
  const openapiVersion = typeof info["version"] === "string" ? info["version"] : "";
  const spec = fs.readFileSync(path.join(ROOT_DIR, "contracts", "spec", "main.tsp"), "utf8");
  const specVersion = /@TypeSpec\.OpenAPI\.info\(#\{\s*title: "Symmetry v2 Protocol",\s*version: "([^"]+)"\s*\}\)/.exec(spec)?.[1] ?? "";
  const versions = [manifest.protocol_version, errors.protocol_version, tsVersion, goVersion, openapiVersion, specVersion];
  if (versions.some((value) => value !== "2.2.0")) throw new Error(`protocol versions disagree: ${JSON.stringify(versions)}`);
  if (compareSemver(manifest.protocol_version, "2.1.0") <= 0) throw new Error("protocol_version was not bumped above 2.1.0");
});

const compareSemver = (left: string, right: string): number => {
  const l = left.split(".").map(Number);
  const r = right.split(".").map(Number);
  for (let index = 0; index < Math.max(l.length, r.length); index += 1) {
    const diff = (l[index] ?? 0) - (r[index] ?? 0);
    if (diff !== 0) return diff;
  }
  return 0;
};

test("every room event kind, run command kind and workroom reply has valid and invalid fixtures", () => {
  const readFixture = (schema: string, bucket: "valid" | "invalid", file: string): unknown =>
    JSON.parse(fs.readFileSync(path.join(SCHEMA_FIXTURES, schema, bucket, file), "utf8"));
  const fixtureKind = (data: unknown): string | null => (isRecord(data) && typeof data["kind"] === "string" ? data["kind"] : null);
  const checkPair = (schema: string, kind: string): void => {
    const validFiles = fixtureFiles(schema, "valid");
    const invalidFiles = fixtureFiles(schema, "invalid").filter((file) => file !== "__unexpected.json");
    const valid = validFiles.filter((file) => fixtureKind(readFixture(schema, "valid", file)) === kind);
    const invalid = invalidFiles.filter((file) => fixtureKind(readFixture(schema, "invalid", file)) === kind);
    if (valid.length === 0) throw new Error(`${schema} kind ${kind} has no valid fixture`);
    if (invalid.length === 0) throw new Error(`${schema} kind ${kind} has no invalid fixture`);
    for (const file of valid) {
      if (!ajvValidators.get(schema)?.(readFixture(schema, "valid", file))) throw new Error(`${schema}/valid/${file} rejected by Ajv`);
      if (!v.safeParse(validators[schema as keyof typeof validators], readFixture(schema, "valid", file)).success) throw new Error(`${schema}/valid/${file} rejected by valibot`);
    }
    for (const file of invalid) {
      if (ajvValidators.get(schema)?.(readFixture(schema, "invalid", file))) throw new Error(`${schema}/invalid/${file} accepted by Ajv`);
      if (v.safeParse(validators[schema as keyof typeof validators], readFixture(schema, "invalid", file)).success) throw new Error(`${schema}/invalid/${file} accepted by valibot`);
    }
  };
  for (const kind of ["message","held_draft","redaction_applied","thread_summary","plan_updated","contract_updated","driver_changed","relay_state","switch_receipt","approval_state","system_notice"]) checkPair("room-event", kind);
  for (const kind of ["steer","abort","approve_tool"]) {
    checkPair("run-command", kind);
    checkPair("run-command-frame-payload", kind);
  }
  for (const schema of new Set(Object.values(workroomChannel.inbound_replies ?? {}))) {
    const valid = fixtureFiles(schema, "valid");
    const invalid = fixtureFiles(schema, "invalid").filter((file) => file !== "__unexpected.json");
    if (valid.length === 0 || invalid.length === 0) throw new Error(`reply model ${schema} lacks positive or negative fixtures`);
  }
});
