import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import process from "node:process";
import { spawnSync } from "node:child_process";
import {
  CONTRACTS_DIR,
  DAEMON_SCHEMA_DIR,
  GENERATED_DIR,
  GENERATED_GO_DIR,
  GENERATED_SCHEMA_DIR,
  GENERATED_TS_DIR,
  GENERATED_VALIDATOR_DIR,
  MAIN_SPEC,
  ROOT_DIR,
  collectSchemaRefs,
  isRecord,
  listJsonFiles,
  readJson,
  schemaNameForModel,
  type JsonRecord,
} from "./lib/contracts.ts";
import { buildErrorCatalog } from "./lib/errors.ts";
import { generateGoSources } from "./lib/go.ts";
import { buildChannels, buildHttpOperations, manifestSchemaNames, type ProtocolManifest } from "./lib/manifest.ts";
import { normalizeSchema } from "./lib/normalize.ts";
import { generateValidatorIndex, generateValidatorSources } from "./lib/validators.ts";

const TSP_CLI = path.join(ROOT_DIR, "node_modules", "@typespec", "compiler", "cmd", "tsp.js");
const OPENAPI_TYPES = path.join(CONTRACTS_DIR, "tooling", "openapi-types.ts");
const ID_BASE = "https://symmetry.dev/contracts/generated/schemas";
const PROTOCOL_VERSION = "2.0.0";
const LEGACY_SCHEMAS = [
  "archive-ingest-request",
  "archive-ingest-response",
  "archive-quarantine-request",
  "archive-search-request",
  "archive-turn",
  "auth-config",
  "auth-session",
  "enroll-request",
  "enroll-response",
  "gdd-control-action",
  "gdd-intent-admit",
  "gdd-intent-create",
  "gdd-publication-result",
  "gdd-stage-intent",
  "harness-approval",
  "harness-approvals",
  "harness-bundle-publish",
  "harness-bundle",
  "harness-drift",
  "harness-merge-proposal-ack",
  "harness-merge-proposal",
  "harness-proposal-consent",
  "harness-report",
  "harness-team-credential",
  "login-session-request",
  "login-start-request",
  "login-start-response",
  "pr-review-packet",
  "pr-review-result",
  "pr-review-submission",
  "recall-token-request",
  "receipt-ack",
  "receipts",
  "relay-envelope",
  "room-event",
  "run-command",
  "switch-completion",
  "terminal-receipt",
  "terminal-transition",
  "workroom-join",
  "workroom-live-frame",
  "worktree-ack",
  "worktree-claim",
  "worktree-heartbeat-ack",
  "worktree-heartbeat",
  "worktree-registration",
  "worktree-release",
] as const;

const expectOk = (label: string, result: ReturnType<typeof spawnSync>): void => {
  if (result.error !== undefined) throw new Error(`${label} failed to start: ${result.error.message}`);
  if (result.status !== 0) {
    throw new Error(`${label} failed (${String(result.status)}):\n${String(result.stderr ?? "")}\n${String(result.stdout ?? "")}`);
  }
};

const compileSpec = (temporary: string): void => {
  const result = spawnSync(process.execPath, [TSP_CLI, "compile", MAIN_SPEC, "--output-dir", temporary], {
    cwd: CONTRACTS_DIR,
    encoding: "utf8",
  });
  expectOk("TypeSpec compile", result);
};

const schemaRefsIn = (schema: unknown, into: Set<string> = new Set()): Set<string> => {
  if (Array.isArray(schema)) {
    for (const entry of schema) schemaRefsIn(entry, into);
    return into;
  }
  if (!isRecord(schema)) return into;
  for (const [key, value] of Object.entries(schema)) {
    if (key === "$ref" && typeof value === "string") {
      const match = /(?:^|\/)([^/]+?)(?:\.schema)?\.json$/.exec(value);
      if (match?.[1] !== undefined) into.add(match[1]);
      continue;
    }
    schemaRefsIn(value, into);
  }
  return into;
};

const writeIfChanged = (file: string, content: string, check: boolean, drift: string[]): void => {
  const current = fs.existsSync(file) ? fs.readFileSync(file, "utf8") : null;
  if (current === content) return;
  if (check) {
    drift.push(path.relative(ROOT_DIR, file));
    return;
  }
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, content);
};

const cleanStale = (directory: string, expected: Set<string>, check: boolean, drift: string[]): void => {
  if (!fs.existsSync(directory)) return;
  for (const entry of fs.readdirSync(directory)) {
    if (expected.has(entry)) continue;
    if (check) drift.push(`${path.relative(ROOT_DIR, path.join(directory, entry))} (stale)`);
    else fs.rmSync(path.join(directory, entry), { recursive: true, force: true });
  }
};

const json = (value: unknown): string => `${JSON.stringify(value, null, 2)}\n`;

const build = (): Map<string, string> => {
  const temporary = fs.mkdtempSync(path.join(os.tmpdir(), "symmetry-tsp-"));
  try {
    compileSpec(temporary);
    const openapiPath = path.join(temporary, "openapi", "openapi.json");
    const schemaDirectory = path.join(temporary, "schemas");
    const openapi = readJson<JsonRecord>(openapiPath);
    const modelToSchema = new Map<string, string>();
    for (const file of listJsonFiles(schemaDirectory)) {
      const model = path.basename(file, ".json");
      modelToSchema.set(model, schemaNameForModel(model));
    }
    const schemaNameFor = (model: string): string => modelToSchema.get(model) ?? schemaNameForModel(model);

    const compiledSchemas = new Map<string, unknown>();
    for (const file of listJsonFiles(schemaDirectory)) {
      const model = path.basename(file, ".json");
      compiledSchemas.set(schemaNameFor(model), readJson<unknown>(file));
    }

    const channelModel = [...modelToSchema.entries()].find(([, schemaName]) => schemaName === "channel-contract")?.[0];
    const channelSchema = channelModel === undefined ? undefined : compiledSchemas.get("channel-contract");
    if (!isRecord(channelSchema)) throw new Error("TypeSpec emitted no ChannelContract schema");

    const http = buildHttpOperations(openapi);
    if (http.length === 0) throw new Error("TypeSpec emitted no HTTP operations");
    const channels = buildChannels(channelSchema);
    const baseManifest = { protocol_version: PROTOCOL_VERSION, http, channels };
    const roots = new Set<string>(manifestSchemaNames(baseManifest));
    roots.add("wire-error");
    roots.add("error-code");
    roots.add("retry-disposition");
    roots.add("run-fence");
    roots.add("run-fence-tuple");
    roots.add("phoenix-frame-tuple");
    roots.add("protocol-version");
    roots.add("harness-kind");
    roots.add("uuid");
    roots.add("sha256-hex");
    roots.add("git-oid");
    roots.add("loose-git-oid");
    roots.add("timestamp");
    roots.add("timestamp-nano");
    for (const legacy of LEGACY_SCHEMAS) roots.add(legacy);

    const reachable = new Set<string>();
    const visit = (name: string): void => {
      if (reachable.has(name)) return;
      const source = compiledSchemas.get(name);
      if (source === undefined) return;
      reachable.add(name);
      for (const ref of schemaRefsIn(source)) visit(schemaNameFor(ref));
    };
    for (const name of roots) {
      if (!compiledSchemas.has(name)) throw new Error(`declared protocol root ${name} was not emitted by TypeSpec`);
      visit(name);
    }
    const shared = [...reachable].sort();

    const normalized = new Map<string, JsonRecord>();
    for (const name of shared) {
      const source = compiledSchemas.get(name);
      if (source === undefined) continue;
      normalized.set(
        name,
        normalizeSchema(source, name, ID_BASE, (model) => schemaNameFor(model)),
      );
    }
    if (!normalized.has("wire-error")) throw new Error("wire-error schema is not reachable");

    const manifest: ProtocolManifest = { ...baseManifest, shared_schemas: shared };
    const errorCatalog = buildErrorCatalog(
      compiledSchemas.get("error-catalog") as JsonRecord,
      compiledSchemas.get("error-code") as JsonRecord,
      compiledSchemas.get("retry-disposition") as JsonRecord,
      PROTOCOL_VERSION,
    );

    const outputs = new Map<string, string>();
    outputs.set(path.join(GENERATED_DIR, "openapi.json"), json(openapi));
    outputs.set(path.join(GENERATED_DIR, "protocol-manifest.json"), json(manifest));
    outputs.set(path.join(GENERATED_DIR, "errors.json"), json(errorCatalog));
    for (const [name, schema] of normalized) {
      outputs.set(path.join(GENERATED_SCHEMA_DIR, `${name}.schema.json`), json(schema));
    }
    for (const [name, schema] of normalized) {
      outputs.set(path.join(DAEMON_SCHEMA_DIR, `${name}.schema.json`), json(schema));
    }

    const validators = generateValidatorSources(normalized);
    for (const validator of validators) {
      outputs.set(path.join(GENERATED_VALIDATOR_DIR, `${validator.name}.ts`), validator.source);
    }
    outputs.set(path.join(GENERATED_VALIDATOR_DIR, "index.ts"), generateValidatorIndex(validators));

    const errorsTs = `export const PROTOCOL_VERSION = ${JSON.stringify(PROTOCOL_VERSION)} as const;
export const PROTOCOL_VERSION_HEADER = "X-Symmetry-Protocol-Version";

export const RETRY_DISPOSITIONS = ${JSON.stringify(errorCatalog.retry_dispositions)} as const;
export type RetryDisposition = (typeof RETRY_DISPOSITIONS)[number];

export const ERROR_RETRY = ${JSON.stringify(errorCatalog.codes, null, 2)} as const satisfies Record<string, RetryDisposition>;
export type ErrorCode = keyof typeof ERROR_RETRY;

export interface WireError {
  error: ErrorCode;
  retry: RetryDisposition;
  detail?: string;
  context?: Record<string, unknown>;
}
`;
    outputs.set(path.join(GENERATED_TS_DIR, "errors.ts"), errorsTs);

    const typesOutput = path.join(temporary, "openapi.d.ts");
    const typesScript = spawnSync(process.execPath, [OPENAPI_TYPES, openapiPath, typesOutput], {
      cwd: ROOT_DIR,
      encoding: "utf8",
    });
    expectOk("openapi-typescript", typesScript);
    outputs.set(path.join(GENERATED_TS_DIR, "openapi.d.ts"), fs.readFileSync(typesOutput, "utf8"));

    for (const go of generateGoSources(manifest, errorCatalog, normalized)) {
      outputs.set(path.join(GENERATED_GO_DIR, go.name), go.source);
    }
    return outputs;
  } finally {
    fs.rmSync(temporary, { recursive: true, force: true });
  }
};

const main = (): void => {
  const check = process.argv.includes("--check");
  const outputs = build();
  const drift: string[] = [];
  for (const [file, content] of outputs) writeIfChanged(file, content, check, drift);

  const expectedSchemas = new Set(
    [...outputs.keys()]
      .filter((file) => path.dirname(file) === GENERATED_SCHEMA_DIR)
      .map((file) => path.basename(file)),
  );
  cleanStale(GENERATED_SCHEMA_DIR, expectedSchemas, check, drift);
  cleanStale(
    DAEMON_SCHEMA_DIR,
    new Set(expectedSchemas),
    check,
    drift,
  );
  const expectedValidators = new Set(
    [...outputs.keys()]
      .filter((file) => path.dirname(file) === GENERATED_VALIDATOR_DIR)
      .map((file) => path.basename(file)),
  );
  cleanStale(GENERATED_VALIDATOR_DIR, expectedValidators, check, drift);
  const expectedGo = new Set(
    [...outputs.keys()]
      .filter((file) => path.dirname(file) === GENERATED_GO_DIR)
      .map((file) => path.basename(file)),
  );
  cleanStale(GENERATED_GO_DIR, expectedGo, check, drift);

  if (drift.length > 0) {
    console.error("generated protocol artifacts drift:");
    for (const file of drift) console.error(`  ${file}`);
    process.exit(1);
  }
  console.log(`${check ? "verified" : "generated"} ${String(outputs.size)} protocol artifacts`);
};

main();
