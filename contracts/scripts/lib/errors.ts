import { isRecord, type JsonRecord } from "./contracts.ts";

export interface ErrorCatalogArtifact {
  protocol_version: string;
  schema: "wire-error";
  retry_dispositions: string[];
  codes: Record<string, string>;
}

const stringValues = (schema: unknown): string[] => {
  if (!isRecord(schema)) return [];
  const enumValues = schema["enum"];
  if (Array.isArray(enumValues)) return enumValues.filter((value): value is string => typeof value === "string");
  const values = schema["anyOf"] ?? schema["oneOf"];
  if (!Array.isArray(values)) return [];
  return values
    .map((entry) => (isRecord(entry) && typeof entry["const"] === "string" ? entry["const"] : null))
    .filter((value): value is string => value !== null);
};

export const buildErrorCatalog = (
  catalogSchema: JsonRecord,
  errorCodeSchema: JsonRecord,
  retrySchema: JsonRecord,
  protocolVersion: string,
): ErrorCatalogArtifact => {
  const retryDispositions = stringValues(retrySchema);
  if (retryDispositions.length === 0) throw new Error("RetryDisposition.json declares no values");
  const codes = stringValues(errorCodeSchema);
  if (codes.length === 0) throw new Error("ErrorCode.json declares no values");

  const properties = catalogSchema["properties"];
  if (!isRecord(properties)) throw new Error("ErrorCatalog.json has no properties");
  const entries: Record<string, string> = {};
  for (const [code, node] of Object.entries(properties)) {
    if (!isRecord(node) || typeof node["const"] !== "string") {
      throw new Error(`ErrorCatalog.${code} is not a literal retry disposition`);
    }
    if (!retryDispositions.includes(node["const"])) {
      throw new Error(`ErrorCatalog.${code} uses unknown retry disposition ${node["const"]}`);
    }
    entries[code] = node["const"];
  }

  const declared = new Set(codes);
  const catalogued = new Set(Object.keys(entries));
  const missing = [...declared].filter((code) => !catalogued.has(code));
  const extra = [...catalogued].filter((code) => !declared.has(code));
  if (missing.length > 0 || extra.length > 0) {
    throw new Error(`ErrorCatalog/ErrorCode drift: missing=${missing.join(",")} extra=${extra.join(",")}`);
  }

  return {
    protocol_version: protocolVersion,
    schema: "wire-error",
    retry_dispositions: retryDispositions,
    codes: entries,
  };
};
