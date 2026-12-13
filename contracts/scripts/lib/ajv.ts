import path from "node:path";
import { Ajv2020 } from "ajv/dist/2020.js";
import addFormats from "ajv-formats";
import { GENERATED_SCHEMA_DIR, listJsonFiles, readJson, type JsonRecord } from "./contracts.ts";

export const SCHEMA_ID_BASE = "https://symmetry.dev/contracts/generated/schemas";

/** Every generated Draft 2020-12 schema, keyed by its manifest name. */
export const loadGeneratedSchemas = (): Map<string, JsonRecord> => {
  const schemas = new Map<string, JsonRecord>();
  for (const file of listJsonFiles(GENERATED_SCHEMA_DIR)) {
    schemas.set(path.basename(file, ".schema.json"), readJson<JsonRecord>(file));
  }
  if (schemas.size === 0) throw new Error(`no generated schemas under ${GENERATED_SCHEMA_DIR}`);
  return schemas;
};

/** One Ajv2020 + ajv-formats instance over the generated schemas, compiled by `$id`. */
export const compileAjv = (schemas: Map<string, JsonRecord> = loadGeneratedSchemas()): Map<string, (data: unknown) => boolean> => {
  const ajv = new Ajv2020({ strict: false, allErrors: false });
  (addFormats as unknown as (instance: Ajv2020) => void)(ajv);
  for (const [name, schema] of schemas) ajv.addSchema(schema, `${SCHEMA_ID_BASE}/${name}.schema.json`);
  const validators = new Map<string, (data: unknown) => boolean>();
  for (const name of schemas.keys()) {
    const validate = ajv.getSchema(`${SCHEMA_ID_BASE}/${name}.schema.json`);
    if (validate === undefined) throw new Error(`Ajv2020 did not compile ${name}`);
    validators.set(name, (data) => validate(data) === true);
  }
  return validators;
};
