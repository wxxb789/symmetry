// HTTP boundary: plain fetch + AbortController + `{ ok, data } | { ok, error }`.
// Every body passes the raw wire guard and a valibot schema before it is used.
import * as v from "valibot";
import { decodeWire, type WireError } from "./wire-json.ts";

export type ApiError =
  | { readonly kind: "network" }
  | { readonly kind: "aborted" }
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

export async function requestJson<S extends v.GenericSchema>(schema: S, url: string, options: RequestOptions = {}): Promise<ApiResult<v.InferOutput<S>>> {
  const method = options.method ?? "GET";
  const headers: Record<string, string> = { accept: "application/json" };
  let body: string | URLSearchParams | undefined;
  if (options.form !== undefined) body = options.form;
  else if (options.body !== undefined) {
    headers["content-type"] = "application/json";
    body = JSON.stringify(options.body);
  }
  if (method !== "GET" && csrfToken !== null && url.startsWith("/")) headers["x-csrf-token"] = csrfToken;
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
    return { ok: false, error: error instanceof DOMException && error.name === "AbortError" ? { kind: "aborted" } : { kind: "network" } };
  }
  const bytes = new Uint8Array(await response.arrayBuffer());
  if (!response.ok) {
    const decoded = decodeWire(AnyJson, bytes);
    return { ok: false, error: { kind: "http", status: response.status, body: decoded.ok ? decoded.data : null } };
  }
  const decoded = decodeWire(schema, bytes);
  return decoded.ok ? { ok: true, data: decoded.data } : { ok: false, error: { kind: "wire", error: decoded.error } };
}
