import { isRecord, mapSchemaRefs, refTarget, type JsonRecord } from "./contracts.ts";

const COMPOSITION_KEYS = ["allOf", "oneOf", "anyOf"] as const;

/**
 * Whether a (childless) schema can validate a JSON object. `unevaluatedProperties: false` is a
 * no-op on scalars, so it is only injected where an object can actually be evaluated.
 */
export const validatesObject = (schema: unknown): boolean => {
  if (schema === true) return true;
  if (!isRecord(schema)) return false;
  if (typeof schema["$ref"] === "string") return true;
  const type = schema["type"];
  if (type === "object" || (Array.isArray(type) && type.includes("object"))) return true;
  if (isRecord(schema["properties"]) && Object.keys(schema["properties"]).length > 0) return true;
  if (schema["additionalProperties"] !== undefined || schema["patternProperties"] !== undefined) return true;
  for (const key of COMPOSITION_KEYS) {
    const branches = schema[key];
    if (Array.isArray(branches) && branches.some(validatesObject)) return true;
  }
  // A schema that names no type, value or composition constrains nothing type-specific, so it accepts objects.
  return type === undefined && schema["const"] === undefined && !Array.isArray(schema["enum"]);
};

const close = (schema: unknown): unknown => {
  if (Array.isArray(schema)) return schema.map(close);
  if (!isRecord(schema)) return schema;

  const result: JsonRecord = {};
  for (const [key, value] of Object.entries(schema)) {
    if (key === "properties" || key === "$defs") {
      if (isRecord(value)) {
        const mapped: JsonRecord = {};
        for (const [name, child] of Object.entries(value)) mapped[name] = close(child);
        result[key] = mapped;
      } else {
        result[key] = value;
      }
      continue;
    }
    if (key === "prefixItems" || COMPOSITION_KEYS.includes(key as (typeof COMPOSITION_KEYS)[number])) {
      result[key] = Array.isArray(value) ? value.map(close) : value;
      continue;
    }
    if (["items", "not", "if", "then", "else", "contains", "additionalProperties", "unevaluatedProperties", "propertyNames"].includes(key)) {
      result[key] = close(value);
      continue;
    }
    result[key] = value;
  }

  if (Array.isArray(result["prefixItems"])) result["items"] = false;

  const compositionBranches = COMPOSITION_KEYS.flatMap((key) => (Array.isArray(result[key]) ? (result[key] as unknown[]) : []));
  const composed = COMPOSITION_KEYS.some((key) => result[key] !== undefined);
  const properties = result["properties"];
  const flatObject = isRecord(properties) && Object.keys(properties).length > 0;
  const emptyClosedObject =
    isRecord(properties) &&
    Object.keys(properties).length === 0 &&
    result["additionalProperties"] === undefined &&
    isRecord(result["unevaluatedProperties"]) &&
    isRecord(result["unevaluatedProperties"]["not"]) &&
    Object.keys(result["unevaluatedProperties"]["not"]).length === 0;
  if (composed) {
    const evaluatesObjects = compositionBranches.some(validatesObject) || flatObject || result["type"] === "object";
    if (evaluatesObjects) result["unevaluatedProperties"] = false;
  } else if (flatObject || emptyClosedObject) {
    result["additionalProperties"] = false;
    delete result["unevaluatedProperties"];
  }

  return result;
};

const rewriteIds = (schema: unknown, idBase: string, modelToSchema: (model: string) => string): unknown => {
  if (Array.isArray(schema)) return schema.map((entry) => rewriteIds(entry, idBase, modelToSchema));
  if (!isRecord(schema)) return schema;
  const result: JsonRecord = {};
  for (const [key, value] of Object.entries(schema)) {
    if (key === "$id" && typeof value === "string") {
      const model = refTarget({ $ref: value });
      result[key] = model === null ? value : `${idBase.replace(/\/$/, "")}/${modelToSchema(model)}.schema.json`;
      continue;
    }
    result[key] = rewriteIds(value, idBase, modelToSchema);
  }
  return result;
};

const stripNestedMeta = (schema: unknown): unknown => {
  if (Array.isArray(schema)) return schema.map(stripNestedMeta);
  if (!isRecord(schema)) return schema;
  const result: JsonRecord = {};
  for (const [key, value] of Object.entries(schema)) {
    if (key === "$defs" && isRecord(value)) {
      const defs: JsonRecord = {};
      for (const [name, definition] of Object.entries(value)) defs[name] = stripNestedMeta(definition);
      result[key] = defs;
      continue;
    }
    result[key] = stripNestedMeta(value);
  }
  delete result["$schema"];
  delete result["$id"];
  return result;
};

export const normalizeSchema = (
  schema: unknown,
  schemaName: string,
  idBase: string,
  modelToSchema: (model: string) => string,
): JsonRecord => {
  const normalized = close(schema) as JsonRecord;
  normalized["$schema"] = "https://json-schema.org/draft/2020-12/schema";
  normalized["$id"] = `${idBase.replace(/\/$/, "")}/${schemaName}.schema.json`;
  const rewritten = rewriteIds(mapSchemaRefs(normalized, modelToSchema), idBase, modelToSchema) as JsonRecord;
  for (const [key, value] of Object.entries(rewritten)) {
    if (key !== "$schema" && key !== "$id") rewritten[key] = stripNestedMeta(value);
  }
  return rewritten;
};
