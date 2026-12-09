import * as v from "valibot";
import { decodeWire, WIRE_MAX_BYTES, type WireError } from "./wire-json.ts";

export type ApiError =
  | { readonly kind: "network" }
  | { readonly kind: "aborted" }
  | { readonly kind: "too_large" }
  | { readonly kind: "http"; readonly status: number; readonly body: unknown }
  | { readonly kind: "wire"; readonly error: WireError };

export type ApiResult<T> = { readonly ok: true; readonly data: T } | { readonly ok: false; readonly error: ApiError };

const AnyJson = v.unknown();
let csrfToken: string | null = null;

/** The session's CSRF token, required on every cookie-authenticated mutation. */
export function setCsrfToken(token: string | null): void {
  csrfToken = token;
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

export async function requestJson<S extends v.GenericSchema>(schema: S, url: string, options: RequestOptions = {}): Promise<ApiResult<v.InferOutput<S>>> {
  const method = options.method ?? "GET";
  const headers: Record<string, string> = { accept: "application/json" };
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
    return { ok: false, error: { kind: "http", status: response.status, body: decoded.ok ? decoded.data : null } };
  }
  const decoded = decodeWire(schema, bytes);
  return decoded.ok ? { ok: true, data: decoded.data } : { ok: false, error: { kind: "wire", error: decoded.error } };
}
