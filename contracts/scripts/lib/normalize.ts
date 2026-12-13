import { isRecord, mapSchemaRefs, refTarget, type JsonRecord } from "./contracts.ts";

const COMPOSITION_KEYS = ["allOf", "oneOf", "anyOf"] as const;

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

  const composed = COMPOSITION_KEYS.some((key) => result[key] !== undefined);
  const properties = result["properties"];
  const flatObject = isRecord(properties) && Object.keys(properties).length > 0;
  if (composed) {
    result["unevaluatedProperties"] = false;
  } else if (flatObject) {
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
