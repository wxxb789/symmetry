import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
export const CONTRACTS_DIR = path.resolve(SCRIPT_DIR, "../..");
export const ROOT_DIR = path.resolve(CONTRACTS_DIR, "..");
export const SPEC_DIR = path.join(CONTRACTS_DIR, "spec");
export const MAIN_SPEC = path.join(SPEC_DIR, "main.tsp");
export const GENERATED_DIR = path.join(CONTRACTS_DIR, "generated");
export const GENERATED_SCHEMA_DIR = path.join(GENERATED_DIR, "schemas");
export const GENERATED_TS_DIR = path.join(CONTRACTS_DIR, "ts", "generated");
export const GENERATED_VALIDATOR_DIR = path.join(GENERATED_TS_DIR, "validators");
export const GENERATED_GO_DIR = path.join(ROOT_DIR, "daemon", "internal", "contracts", "gen");
export const DAEMON_SCHEMA_DIR = path.join(ROOT_DIR, "daemon", "internal", "contracts", "schemas");

const SCHEMA_NAME_OVERRIDES: Readonly<Record<string, string>> = {
  WorkroomJoinResponse: "workroom-join",
  WorkroomLiveFrame: "workroom-live-frame",
  Receipts: "receipts",
  GddStageIntentCreate: "gdd-intent-create",
  GddStageIntentAdmit: "gdd-intent-admit",
};

export const kebab = (value: string): string =>
  value
    .replace(/([a-z0-9])([A-Z])/g, "$1-$2")
    .replace(/([A-Z]+)([A-Z][a-z])/g, "$1-$2")
    .toLowerCase();

export const schemaNameForModel = (model: string): string => SCHEMA_NAME_OVERRIDES[model] ?? kebab(model);

export const camel = (value: string): string => {
  const parts = value.split(/[^A-Za-z0-9]+/).filter((part) => part.length > 0);
  return parts
    .map((part, index) =>
      index === 0
        ? (part[0]?.toLowerCase() ?? "") + part.slice(1)
        : (part[0]?.toUpperCase() ?? "") + part.slice(1),
    )
    .join("")
    .replace(/[^A-Za-z0-9_]/g, "");
};

export const pascal = (value: string): string => {
  const camelValue = camel(value);
  return camelValue.length === 0 ? camelValue : camelValue[0]?.toUpperCase() + camelValue.slice(1);
};

export const readJson = <T>(file: string): T => JSON.parse(fs.readFileSync(file, "utf8")) as T;

export const listJsonFiles = (directory: string): string[] =>
  fs.existsSync(directory)
    ? fs
        .readdirSync(directory)
        .filter((name) => name.endsWith(".json"))
        .sort()
        .map((name) => path.join(directory, name))
    : [];

export type JsonRecord = Record<string, unknown>;

export const isRecord = (value: unknown): value is JsonRecord =>
  typeof value === "object" && value !== null && !Array.isArray(value);

export const refTarget = (value: unknown): string | null => {
  if (!isRecord(value) || typeof value["$ref"] !== "string") return null;
  const ref = value["$ref"];
  const base = ref.split("/").pop() ?? "";
  if (base.endsWith(".schema.json")) return base.slice(0, -".schema.json".length);
  return base.endsWith(".json") ? base.slice(0, -".json".length) : null;
};

export const modelRefTarget = (value: unknown): string | null => refTarget(value);

export const anyRefTarget = (value: unknown): string | null => {
  if (!isRecord(value) || typeof value["$ref"] !== "string") return null;
  const base = value["$ref"].split("/").pop() ?? "";
  if (base.length === 0) return null;
  return base.endsWith(".json") ? base.slice(0, -".json".length) : base;
};

export const mapSchemaRefs = (schema: unknown, mapper: (model: string) => string): unknown => {
  if (Array.isArray(schema)) return schema.map((entry) => mapSchemaRefs(entry, mapper));
  if (!isRecord(schema)) return schema;
  const result: JsonRecord = {};
  for (const [key, value] of Object.entries(schema)) {
    if (key === "$ref" && typeof value === "string") {
      const target = refTarget({ $ref: value });
      result[key] = target === null ? value : `${mapper(target)}.schema.json`;
      continue;
    }
    result[key] = mapSchemaRefs(value, mapper);
  }
  return result;
};

export const collectSchemaRefs = (schema: unknown, into: Set<string> = new Set()): Set<string> => {
  if (Array.isArray(schema)) {
    for (const entry of schema) collectSchemaRefs(entry, into);
    return into;
  }
  if (!isRecord(schema)) return into;
  for (const [key, value] of Object.entries(schema)) {
    if (key === "$ref" && typeof value === "string") {
      const target = refTarget({ $ref: value });
      if (target !== null) into.add(target);
      continue;
    }
    collectSchemaRefs(value, into);
  }
  return into;
};
