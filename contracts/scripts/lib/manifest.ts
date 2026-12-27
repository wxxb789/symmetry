import { anyRefTarget, isRecord, schemaNameForModel, type JsonRecord } from "./contracts.ts";

export interface HttpOperation {
  method: string;
  path: string;
  operation_id: string;
  producer: string;
  credential: string;
  idempotency: string;
  "x-transition"?: string;
  "x-idempotency-key"?: string;
  body_cap_bytes: number;
  decompressed_body_cap_bytes?: number;
  protocol_version_required: boolean;
  request_schema: string | null;
  response: { status: number; schema: string | null } | null;
  responses: Array<{ status: number; schema: string | null }>;
  parameters: Array<{ in: string; name: string; required: boolean; schema: string | null }>;
}

export interface ChannelOperation {
  topic: string;
  producer: string;
  credential: string;
  idempotency: string;
  body_cap_bytes: number;
  join: { request: string | null; reply: string | null } | null;
  inbound_producers?: Record<string, string>;
  inbound_credentials?: Record<string, string>;
  "x-transition"?: Record<string, string>;
  "x-idempotency-key"?: Record<string, string>;
  inbound: Array<{ event: string; schema: string | null }>;
  inbound_replies?: Record<string, string>;
  outbound: Array<{ event: string; schema: string | null }>;
  replies: Array<{ event: string; schema: string | null }>;
  control_events: Array<{ event: string; value: string }>;
}

export interface ProtocolManifest {
  protocol_version: string;
  http: HttpOperation[];
  channels: ChannelOperation[];
  shared_schemas: string[];
}

const schemaNameOf = (node: unknown): string | null => {
  const model = anyRefTarget(node);
  if (model !== null) return schemaNameForModel(model);
  if (!isRecord(node)) return null;
  for (const key of ["oneOf", "anyOf", "allOf"]) {
    const options = node[key];
    if (!Array.isArray(options)) continue;
    for (const option of options) {
      const name = schemaNameOf(option);
      if (name !== null) return name;
    }
  }
  return null;
};

const contentSchema = (content: unknown): unknown => {
  if (!isRecord(content)) return null;
  const json = content["application/json"];
  if (!isRecord(json)) return null;
  return json["schema"] ?? null;
};

const stringExtension = (value: unknown): string => (typeof value === "string" ? value : "");

const numberExtension = (value: unknown): number => (typeof value === "number" ? value : 0);

const operationFrom = (path: string, method: string, raw: unknown): HttpOperation => {
  if (!isRecord(raw)) throw new Error(`operation ${method} ${path} is not an object`);
  const headerRefs = new Set<string>();
  const parameters = Array.isArray(raw["parameters"])
    ? raw["parameters"].filter(isRecord).flatMap((parameter) => {
        const ref = parameter["$ref"];
        if (typeof ref === "string") {
          const name = ref.split("/").pop() ?? "";
          if (name === "ProtocolHeaders") headerRefs.add("required");
          if (name === "OptionalProtocolHeaders") headerRefs.add("optional");
          return [];
        }
        const name = stringExtension(parameter["name"]);
        if (name.length === 0) return [];
        if (parameter["in"] === "header" && name.toLowerCase() === "x-symmetry-protocol-version") {
          headerRefs.add(parameter["required"] === true ? "required" : "optional");
          return [];
        }
        return [{
          in: stringExtension(parameter["in"]),
          name,
          required: parameter["required"] === true,
          schema: schemaNameOf(parameter["schema"]),
        }];
      })
    : [];

  const requestBody = isRecord(raw["requestBody"]) ? raw["requestBody"] : null;
  const requestSchema = requestBody === null ? null : schemaNameOf(contentSchema(requestBody["content"]));

  const responses = isRecord(raw["responses"]) ? raw["responses"] : {};
  const allStatuses = Object.keys(responses)
    .map((status) => Number(status))
    .filter((status) => Number.isInteger(status) && status >= 200 && status < 600)
    .sort((left, right) => left - right);
  const declaredResponses = allStatuses.map((code) => {
    const entry = responses[String(code)];
    return {
      status: code,
      schema: isRecord(entry) ? schemaNameOf(contentSchema(entry["content"])) : null,
    };
  });
  const primaryResponse = declaredResponses.find((entry) => entry.status >= 200 && entry.status < 300) ?? null;
  const decompressedCap = numberExtension(raw["x-decompressed-body-cap-bytes"]);
  const transition = stringExtension(raw["x-transition"]);
  const idempotencyKey = stringExtension(raw["x-idempotency-key"]);

  return {
    method: method.toUpperCase(),
    path,
    operation_id: stringExtension(raw["operationId"]),
    producer: stringExtension(raw["x-producer"]),
    credential: stringExtension(raw["x-credential"]),
    idempotency: stringExtension(raw["x-idempotency"]),
    ...(transition ? { "x-transition": transition } : {}),
    ...(idempotencyKey ? { "x-idempotency-key": idempotencyKey } : {}),
    body_cap_bytes: numberExtension(raw["x-body-cap-bytes"]),
    ...(decompressedCap > 0 ? { decompressed_body_cap_bytes: decompressedCap } : {}),
    protocol_version_required: headerRefs.has("required"),
    request_schema: requestSchema,
    response: primaryResponse,
    responses: declaredResponses,
    parameters,
  };
};

export const buildHttpOperations = (openapi: JsonRecord): HttpOperation[] => {
  const paths = openapi["paths"];
  if (!isRecord(paths)) throw new Error("openapi.json is missing paths");
  const operations: HttpOperation[] = [];
  for (const path of Object.keys(paths).sort()) {
    const item = paths[path];
    if (!isRecord(item)) continue;
    for (const method of Object.keys(item).sort()) {
      if (!["get", "post", "put", "patch", "delete"].includes(method)) continue;
      operations.push(operationFrom(path, method, item[method]));
    }
  }
  return operations.sort((left, right) => `${left.path} ${left.method}`.localeCompare(`${right.path} ${right.method}`));
};

const eventList = (container: unknown): Array<{ event: string; schema: string | null }> => {
  if (!isRecord(container) || !isRecord(container["properties"])) return [];
  return Object.entries(container["properties"])
    .map(([event, schema]) => ({ event, schema: schemaNameOf(schema) }))
    .sort((left, right) => left.event.localeCompare(right.event));
};

const literal = (container: unknown, key: string): string => {
  if (!isRecord(container) || !isRecord(container["properties"])) return "";
  const node = container["properties"][key];
  if (!isRecord(node)) return "";
  const enumValues = node["enum"];
  const value = node["const"] ?? (Array.isArray(enumValues) ? enumValues[0] : undefined);
  return typeof value === "string" ? value : "";
};

/** The compile-time scalar a literal property compiles to (`{ "const": 1048576 }` or a single-value `enum`). */
const constantValue = (container: unknown, key: string): unknown => {
  if (!isRecord(container) || !isRecord(container["properties"])) return undefined;
  const node = container["properties"][key];
  if (!isRecord(node)) return undefined;
  const enumValues = node["enum"];
  return node["const"] ?? (Array.isArray(enumValues) ? enumValues[0] : undefined);
};

const numberLiteral = (container: unknown, key: string): number => {
  const value = constantValue(container, key);
  return typeof value === "number" ? value : 0;
};

const controlEvents = (container: unknown): Array<{ event: string; value: string }> => {
  if (!isRecord(container) || !isRecord(container["properties"])) return [];
  return Object.keys(container["properties"])
    .sort()
    .map((event) => {
      const value = constantValue(container, event);
      return { event, value: typeof value === "string" ? value : "" };
    });
};

const stringMap = (container: unknown): Record<string, string> | undefined => {
  if (!isRecord(container) || !isRecord(container["properties"])) return undefined;
  const entries = Object.keys(container["properties"])
    .sort()
    .flatMap((key) => {
      const value = constantValue(container, key);
      return typeof value === "string" && value.length > 0 ? [[key, value] as const] : [];
    });
  return entries.length > 0 ? Object.fromEntries(entries) : undefined;
};

const schemaMap = (container: unknown): Record<string, string> | undefined => {
  if (!isRecord(container)) return undefined;
  const properties = container["properties"];
  if (!isRecord(properties)) return undefined;
  const entries = Object.keys(properties)
    .sort()
    .flatMap((key) => {
      const schema = schemaNameOf(properties[key]);
      return schema === null ? [] : [[key, schema] as const];
    });
  return entries.length > 0 ? Object.fromEntries(entries) : undefined;
};

const channelFrom = (topicKey: string, contract: unknown): ChannelOperation => {
  if (!isRecord(contract) || !isRecord(contract["properties"])) {
    throw new Error(`channel ${topicKey} has no properties`);
  }
  const properties = contract["properties"];
  const get = (key: string): unknown => properties[key];
  const join = get("join");
  const joinReply = get("join_reply");
  const control = get("control_events");
  const inboundProducers = stringMap(get("inbound_producers"));
  const inboundCredentials = stringMap(get("inbound_credentials"));
  const inboundReplies = schemaMap(get("inbound_replies"));
  const transitions = stringMap(get("x-transition"));
  const idempotencyKeys = stringMap(get("x-idempotency-key"));
  return {
    topic: literal(contract, "topic"),
    producer: literal(contract, "producer"),
    credential: literal(contract, "credential"),
    idempotency: literal(contract, "idempotency"),
    body_cap_bytes: numberLiteral(contract, "body_cap_bytes"),
    join:
      join === undefined
        ? null
        : {
            request: schemaNameOf(join),
            reply: joinReply === undefined ? null : schemaNameOf(joinReply),
          },
    ...(inboundProducers !== undefined ? { inbound_producers: inboundProducers } : {}),
    ...(inboundCredentials !== undefined ? { inbound_credentials: inboundCredentials } : {}),
    ...(inboundReplies !== undefined ? { inbound_replies: inboundReplies } : {}),
    ...(transitions !== undefined ? { "x-transition": transitions } : {}),
    ...(idempotencyKeys !== undefined ? { "x-idempotency-key": idempotencyKeys } : {}),
    inbound: eventList(get("inbound")),
    outbound: eventList(get("outbound")),
    replies: eventList(get("replies")),
    control_events: controlEvents(control),
  };
};

export const buildChannels = (channelSchema: JsonRecord): ChannelOperation[] => {
  const properties = channelSchema["properties"];
  if (!isRecord(properties)) throw new Error("ChannelContract.json has no properties");
  return Object.keys(properties)
    .sort()
    .map((key) => channelFrom(key, properties[key]));
};

export const manifestSchemaNames = (manifest: Omit<ProtocolManifest, "shared_schemas">): string[] => {
  const names = new Set<string>();
  for (const operation of manifest.http) {
    if (operation.request_schema !== null) names.add(operation.request_schema);
    const responseSchema = operation.response?.schema;
    if (responseSchema != null) names.add(responseSchema);
    for (const entry of operation.responses) {
      if (entry.schema !== null) names.add(entry.schema);
    }
    for (const parameter of operation.parameters) {
      if (parameter.schema !== null) names.add(parameter.schema);
    }
  }
  for (const channel of manifest.channels) {
    const joinRequest = channel.join?.request;
    const joinReply = channel.join?.reply;
    if (joinRequest != null) names.add(joinRequest);
    if (joinReply != null) names.add(joinReply);
    for (const event of [...channel.inbound, ...channel.outbound, ...channel.replies]) {
      if (event.schema !== null) names.add(event.schema);
    }
    for (const schema of Object.values(channel.inbound_replies ?? {})) names.add(schema);
  }
  return [...names].sort();
};
