/**
 * Browser-safe contract surface: the strict raw-JSON scanner, the closed error
 * catalog and the compile-time zero-`eval` valibot validators.
 *
 * Nothing here imports `node:*` or `ajv`, so a strict-CSP SPA can consume the
 * protocol contract without bundling a code-generating validator.
 */
export { scanWireJson, parseWireJson, isWireObject } from "./wire-json.ts";
export type { WireFailureCode, WireScanResult } from "./wire-json.ts";
export { ERROR_RETRY, PROTOCOL_VERSION, PROTOCOL_VERSION_HEADER, RETRY_DISPOSITIONS } from "./generated/errors.ts";
export type { ErrorCode, RetryDisposition, WireError } from "./generated/errors.ts";
export { validators as protocolValidators } from "./generated/validators/index.ts";
export type { SchemaName as ProtocolSchemaName } from "./generated/validators/index.ts";
export type {
  components as ProtocolComponents,
  operations as ProtocolOperations,
  paths as ProtocolPaths,
} from "./generated/openapi.d.ts";
