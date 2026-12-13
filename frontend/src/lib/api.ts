import * as v from "valibot";
import { PROTOCOL_VERSION, PROTOCOL_VERSION_HEADER, retryDisposition, type RetryDisposition } from "./protocol.ts";
import { decodeWire, WIRE_MAX_BYTES, type WireError } from "./wire-json.ts";

export type ApiError =
  | { readonly kind: "network" }
  | { readonly kind: "aborted" }
  | { readonly kind: "too_large" }
  | { readonly kind: "http"; readonly status: number; readonly body: unknown; readonly retry: RetryDisposition | null }
  | { readonly kind: "wire"; readonly error: WireError };

export type ApiResult<T> = { readonly ok: true; readonly data: T } | { readonly ok: false; readonly error: ApiError };

const AnyJson = v.unknown();
let csrfToken: string | null = null;
const groupRevalidationListeners = new Set<() => void>();

/** The session's CSRF token, required on every cookie-authenticated mutation. */
export function setCsrfToken(token: string | null): void {
  csrfToken = token;
}

export function isGroupRevalidationError(error: ApiError): boolean {
  return (
    error.kind === "http" &&
    error.status === 403 &&
    typeof error.body === "object" &&
    error.body !== null &&
    "error" in error.body &&
    (error.body as Record<string, unknown>)["error"] === "group_revalidation_required"
  );
}

/** Subscribes to same-origin HTTP 403 `group_revalidation_required` responses across API calls. */
export function onGroupRevalidationRequired(listener: () => void): () => void {
  groupRevalidationListeners.add(listener);
  return () => {
    groupRevalidationListeners.delete(listener);
  };
}

export interface RequestOptions {
  readonly method?: "GET" | "POST" | "PUT" | "DELETE";
  readonly body?: unknown;
  readonly form?: URLSearchParams;
  readonly signal?: AbortSignal;
  readonly credentials?: RequestCredentials;
}

const transportError = (error: unknown): ApiError =>
  error instanceof DOMException && error.name === "AbortError" ? { kind: "aborted" } : { kind: "network" };

/** Reads the body while it stays within WIRE_MAX_BYTES; never buffers an oversized response. */
async function readBounded(response: Response): Promise<Uint8Array | ApiError> {
  if (response.body === null) return new Uint8Array();
  if (Number(response.headers.get("content-length")) > WIRE_MAX_BYTES) {
    await response.body.cancel().catch(() => undefined);
    return { kind: "too_large" };
  }
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > WIRE_MAX_BYTES) {
        await reader.cancel().catch(() => undefined);
        return { kind: "too_large" };
      }
      chunks.push(value);
    }
  } catch (error) {
    return transportError(error);
  }
  const bytes = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return bytes;
}

async function fetchBoundedBytes(url: string, options: RequestOptions): Promise<ApiResult<Uint8Array>> {
  const method = options.method ?? "GET";
  const headers: Record<string, string> = {
    accept: "application/json",
    [PROTOCOL_VERSION_HEADER]: PROTOCOL_VERSION,
  };
  let body: string | URLSearchParams | undefined;
  if (options.form !== undefined) body = options.form;
  else if (options.body !== undefined) {
    headers["content-type"] = "application/json";
    body = JSON.stringify(options.body);
  }
  if (method !== "GET" && csrfToken !== null && url.startsWith("/")) headers["x-symmetry-csrf"] = csrfToken;
  let response: Response;
  try {
    response = await fetch(url, {
      method,
      headers,
      credentials: options.credentials ?? "same-origin",
      ...(body === undefined ? {} : { body }),
      ...(options.signal === undefined ? {} : { signal: options.signal }),
    });
  } catch (error) {
    return { ok: false, error: transportError(error) };
  }
  const bytes = await readBounded(response);
  if (!(bytes instanceof Uint8Array)) return { ok: false, error: bytes };
  if (!response.ok) {
    const decoded = decodeWire(AnyJson, bytes);
    const errorBody = decoded.ok ? decoded.data : null;
    const error: ApiError = { kind: "http", status: response.status, body: errorBody, retry: retryDisposition(errorBody) };
    if (url.startsWith("/") && isGroupRevalidationError(error)) {
      for (const listener of Array.from(groupRevalidationListeners)) listener();
    }
    return { ok: false, error };
  }
  return { ok: true, data: bytes };
}

export async function requestJson<S extends v.GenericSchema>(schema: S, url: string, options: RequestOptions = {}): Promise<ApiResult<v.InferOutput<S>>> {
  const fetched = await fetchBoundedBytes(url, options);
  if (!fetched.ok) return fetched;
  const decoded = decodeWire(schema, fetched.data);
  return decoded.ok ? { ok: true, data: decoded.data } : { ok: false, error: { kind: "wire", error: decoded.error } };
}

/** Same-origin mutation expecting an empty (e.g. 204 No Content) or ignored response body. */
export async function requestVoid(url: string, options: RequestOptions = {}): Promise<ApiResult<void>> {
  const fetched = await fetchBoundedBytes(url, { ...options, method: options.method ?? "POST" });
  return fetched.ok ? { ok: true, data: undefined } : fetched;
}
