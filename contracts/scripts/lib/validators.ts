import { camel, isRecord, refTarget, schemaNameForModel, type JsonRecord } from "./contracts.ts";

export interface ValidatorSource {
  name: string;
  source: string;
}

interface EmitContext {
  name: string;
  imports: Set<string>;
  localDefs: string[];
}

const quote = (value: string): string => JSON.stringify(value);

const propertyKey = (value: string): string => (/^[A-Za-z_$][A-Za-z0-9_$]*$/.test(value) ? value : quote(value));

const literalList = (values: readonly unknown[]): string => `v.union([${values.map((value) => `v.literal(${JSON.stringify(value)})`).join(", ")}])`;

const UUID_PATTERN = "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$";
/** Formats this emitter reproduces exactly; anything else is a build error instead of a silent divergence. */
const SUPPORTED_FORMATS: Readonly<Record<string, true>> = { uuid: true };

const emitString = (schema: JsonRecord, context: EmitContext): string => {
  const checks: string[] = [];
  const format = schema["format"];
  if (typeof format === "string" && SUPPORTED_FORMATS[format] !== true) {
    throw new Error(`${context.name}: valibot emitter does not support JSON Schema format "${format}"`);
  }
  const pattern = typeof schema["pattern"] === "string" ? schema["pattern"] : format === "uuid" ? UUID_PATTERN : null;
  if (pattern !== null) checks.push(`v.regex(new RegExp(${quote(pattern)}))`);
  if (typeof schema["minLength"] === "number") {
    checks.push(`v.check((value) => [...value].length >= ${String(schema["minLength"])}, "minLength")`);
  }
  if (typeof schema["maxLength"] === "number") {
    checks.push(`v.check((value) => [...value].length <= ${String(schema["maxLength"])}, "maxLength")`);
  }
  return checks.length === 0 ? "v.string()" : `v.pipe(v.string(), ${checks.join(", ")})`;
};

const emitNumber = (schema: JsonRecord): string => {
  const checks: string[] = [];
  if (schema["type"] === "integer") checks.push("v.integer()");
  if (typeof schema["minimum"] === "number") checks.push(`v.minValue(${String(schema["minimum"])})`);
  if (typeof schema["maximum"] === "number") checks.push(`v.maxValue(${String(schema["maximum"])})`);
  return checks.length === 0 ? "v.number()" : `v.pipe(v.number(), ${checks.join(", ")})`;
};

const objectChecks = (schema: JsonRecord): string[] => {
  const checks: string[] = [];
  const guarded = (condition: string, name: string): string =>
    `v.check((value) => { if (typeof value !== "object" || value === null || Array.isArray(value)) return true; return ${condition}; }, ${quote(name)})`;
  if (typeof schema["minProperties"] === "number") {
    checks.push(guarded(`Object.keys(value).length >= ${String(schema["minProperties"])}`, "minProperties"));
  }
  if (typeof schema["maxProperties"] === "number") {
    checks.push(guarded(`Object.keys(value).length <= ${String(schema["maxProperties"])}`, "maxProperties"));
  }
  const dependent = schema["dependentRequired"];
  if (isRecord(dependent)) {
    const clauses = Object.entries(dependent).flatMap(([key, value]) => {
      if (!Array.isArray(value)) return [];
      const deps = value.filter((entry): entry is string => typeof entry === "string");
      return [`!(${quote(key)} in value) || (${deps.map((dep) => `${quote(dep)} in value`).join(" && ")})`];
    });
    if (clauses.length > 0) {
      checks.push(guarded(clauses.map((clause) => `(${clause})`).join(" && "), "dependentRequired"));
    }
  }
  return checks;
};

/**
 * A JSON object with no declared members. The count checks must run on the raw input: a
 * `v.record` output drops reserved names (`__proto__`, ...) that Ajv's `maxProperties` counts.
 */
const recordWithChecks = (checks: readonly string[]): string =>
  checks.length === 0
    ? "v.record(v.string(), v.unknown())"
    : `v.pipe(v.custom<Record<string, unknown>>((input) => typeof input === "object" && input !== null && !Array.isArray(input), "object"), ${checks.join(", ")}, v.record(v.string(), v.unknown()))`;

const emitObject = (schema: JsonRecord, context: EmitContext): string => {
  const properties = isRecord(schema["properties"]) ? schema["properties"] : {};
  const required = new Set(Array.isArray(schema["required"]) ? schema["required"].filter((key): key is string => typeof key === "string") : []);
  const fields = Object.entries(properties).map(([name, child]) => {
    const value = emitSchema(child, context);
    return `${propertyKey(name)}: ${required.has(name) ? value : `v.optional(${value})`}`;
  });
  const checks = objectChecks(schema);
  const additional = schema["additionalProperties"] ?? schema["unevaluatedProperties"];
  let object: string;
  if (isRecord(additional)) {
    const rest = emitSchema(additional, context);
    object = fields.length > 0 ? `v.objectWithRest({ ${fields.join(", ")} }, ${rest})` : `v.record(v.string(), ${rest})`;
  } else if (additional === false) {
    object = `v.strictObject({ ${fields.join(", ")} })`;
  } else if (fields.length > 0) {
    object = `${additional === true ? "v.looseObject" : "v.object"}({ ${fields.join(", ")} })`;
  } else {
    return recordWithChecks(checks);
  }
  return checks.length === 0 ? object : `v.pipe(${object}, ${checks.join(", ")})`;
};

const emitArray = (schema: JsonRecord, context: EmitContext): string => {
  const checks: string[] = [];
  let array: string;
  if (Array.isArray(schema["prefixItems"])) {
    // `items: false` closes the tuple; `v.tuple` would silently accept extra elements.
    const tuple = schema["items"] === false ? "v.strictTuple" : "v.tuple";
    array = `${tuple}([${schema["prefixItems"].map((entry) => emitSchema(entry, context)).join(", ")}])`;
  } else {
    const items = schema["items"] === undefined || schema["items"] === false ? "v.unknown()" : emitSchema(schema["items"], context);
    array = `v.array(${items})`;
  }
  if (typeof schema["minItems"] === "number") checks.push(`v.minLength(${String(schema["minItems"])})`);
  if (typeof schema["maxItems"] === "number") checks.push(`v.maxLength(${String(schema["maxItems"])})`);
  if (schema["uniqueItems"] === true) {
    checks.push(`v.check((items) => new Set(items.map((item) => JSON.stringify(item))).size === items.length, "uniqueItems")`);
  }
  return checks.length === 0 ? array : `v.pipe(${array}, ${checks.join(", ")})`;
};

const STRING_CONSTRAINT_KEYS = ["minLength", "maxLength", "pattern", "format"] as const;
const NUMBER_CONSTRAINT_KEYS = ["minimum", "maximum"] as const;

/**
 * Scalar keywords beside `anyOf`/`oneOf` apply only to the matching branch type; carry them
 * into the non-null branch so nullable unions keep `maxLength`/`pattern`/bounds checks.
 */
const withUnionConstraints = (schema: JsonRecord, branch: unknown): unknown => {
  if (!isRecord(branch)) return branch;
  const type = branch["type"];
  const keys =
    type === "string" ? STRING_CONSTRAINT_KEYS : type === "integer" || type === "number" ? NUMBER_CONSTRAINT_KEYS : null;
  if (keys === null) return branch;
  const merged: JsonRecord = { ...branch };
  let changed = false;
  for (const key of keys) {
    if (schema[key] !== undefined && merged[key] === undefined) {
      merged[key] = schema[key];
      changed = true;
    }
  }
  return changed ? merged : branch;
};

const emitUnion = (schema: JsonRecord, context: EmitContext): string => {
  const options = (schema["anyOf"] ?? schema["oneOf"]) as unknown[];
  if (!Array.isArray(options)) return "v.unknown()";
  if (options.length === 2) {
    const nullIndex = options.findIndex((entry) => isRecord(entry) && entry["type"] === "null");
    if (nullIndex >= 0) {
      const other = options[1 - nullIndex];
      return `v.nullable(${emitSchema(withUnionConstraints(schema, other), context)})`;
    }
  }
  const values = options.filter((entry) => isRecord(entry) && typeof entry["const"] === "string").map((entry) => (entry as JsonRecord)["const"]);
  if (values.length === options.length && values.length > 0) return literalList(values);
  return `v.union([${options.map((entry) => emitSchema(entry, context)).join(", ")}])`;
};

const emitSchema = (schema: unknown, context: EmitContext): string => {
  if (schema === true || schema === undefined) return "v.unknown()";
  if (schema === false) return "v.never()";
  if (!isRecord(schema)) return "v.unknown()";

  const ref = refTarget(schema);
  if (ref !== null) {
    const local = ref.startsWith("#/$defs/") ? `def${ref.slice("#/$defs/".length).replace(/[^A-Za-z0-9]/g, "")}` : null;
    if (local !== null) return local;
    const schemaName = schemaNameForModel(ref);
    const identifier = camel(schemaName);
    context.imports.add(`import { ${identifier} } from "./${schemaName}.ts";`);
    return identifier;
  }

  const localRef = schema["$ref"];
  if (typeof localRef === "string" && localRef.startsWith("#/$defs/")) {
    return `def${localRef.slice("#/$defs/".length).replace(/[^A-Za-z0-9]/g, "")}`;
  }

  if (schema["const"] !== undefined) return `v.literal(${JSON.stringify(schema["const"])})`;
  if (Array.isArray(schema["enum"])) {
    const values = schema["enum"];
    return values.every((value) => typeof value === "string") ? `v.picklist([${values.map((value) => JSON.stringify(value)).join(", ")}])` : literalList(values);
  }
  if (schema["anyOf"] !== undefined || schema["oneOf"] !== undefined) {
    const union = emitUnion(schema, context);
    const checks = objectChecks(schema);
    return checks.length === 0 ? union : `v.pipe(${union}, ${checks.join(", ")})`;
  }
  if (Array.isArray(schema["allOf"])) {
    // `v.strictObject` branches under `v.intersect` reject each other's members, so an `allOf`
    // closed by `unevaluatedProperties: false` cannot be reproduced faithfully. Fail the build
    // instead of emitting a validator that disagrees with Ajv2020.
    if (schema["unevaluatedProperties"] === false) {
      throw new Error(`${context.name}: valibot emitter does not support allOf with unevaluatedProperties:false`);
    }
    return `v.intersect([${schema["allOf"].map((entry) => emitSchema(entry, context)).join(", ")}])`;
  }

  const type = schema["type"];
  if (Array.isArray(type)) {
    const nonNull = type.filter((entry) => entry !== "null");
    if (nonNull.length === 1) {
      const inner = emitSchema({ ...schema, type: nonNull[0] }, context);
      return type.includes("null") ? `v.nullable(${inner})` : inner;
    }
    return `v.union([${type.map((entry) => emitSchema({ ...schema, type: entry }, context)).join(", ")}])`;
  }
  if (type === "string") return emitString(schema, context);
  if (type === "integer" || type === "number") return emitNumber(schema);
  if (type === "boolean") return "v.boolean()";
  if (type === "null") return "v.null()";
  if (type === "array") return emitArray(schema, context);
  if (type === "object" || isRecord(schema["properties"])) return emitObject(schema, context);
  const checks = objectChecks(schema);
  return checks.length === 0 ? "v.unknown()" : recordWithChecks(checks);
};

const localRefs = (value: unknown, into: Set<string> = new Set()): Set<string> => {
  if (Array.isArray(value)) {
    for (const entry of value) localRefs(entry, into);
    return into;
  }
  if (!isRecord(value)) return into;
  for (const [key, entry] of Object.entries(value)) {
    if (key === "$ref" && typeof entry === "string" && entry.startsWith("#/$defs/")) {
      into.add(entry.slice("#/$defs/".length));
      continue;
    }
    localRefs(entry, into);
  }
  return into;
};

const emitLocalDefs = (schema: JsonRecord, context: EmitContext): void => {
  if (!isRecord(schema["$defs"])) return;
  const defs = schema["$defs"];
  const pending = new Map(Object.entries(defs));
  const emitted = new Set<string>();
  const emitOne = (name: string): void => {
    if (emitted.has(name)) return;
    const definition = pending.get(name);
    if (definition === undefined) return;
    for (const dependency of localRefs(definition)) emitOne(dependency);
    const identifier = `def${name.replace(/[^A-Za-z0-9]/g, "")}`;
    context.localDefs.push(`const ${identifier} = ${emitSchema(definition, context)};`);
    emitted.add(name);
  };
  for (const name of pending.keys()) emitOne(name);
};

export const generateValidatorSources = (schemas: Map<string, JsonRecord>): ValidatorSource[] =>
  [...schemas.entries()]
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([name, schema]) => {
      const context: EmitContext = { name, imports: new Set(), localDefs: [] };
      emitLocalDefs(schema, context);
      const expression = emitSchema(schema, context);
      const identifier = camel(name);
      const body = [...context.imports].sort().join("\n");
      const imports = body.length === 0 ? 'import * as v from "valibot";' : `import * as v from "valibot";\n${body}`;
      const local = context.localDefs.length === 0 ? "" : `\n${context.localDefs.join("\n")}\n`;
      return {
        name,
        source: `${imports}\n${local}\nexport const ${identifier} = ${expression};\n`,
      };
    });

export const generateValidatorIndex = (sources: readonly ValidatorSource[]): string => {
  const imports = sources.map((source) => `import { ${camel(source.name)} } from "./${source.name}.ts";`).join("\n");
  const entries = sources.map((source) => `  ${quote(source.name)}: ${camel(source.name)},`).join("\n");
  return `${imports}\n\nexport const validators = {\n${entries}\n} as const;\n\nexport type SchemaName = keyof typeof validators;\nexport type Validator = (typeof validators)[SchemaName];\n`;
};
