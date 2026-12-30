import * as v from "valibot";
import { isGroupRevalidationError, requestJson, requestVoid, setCsrfToken, type ApiError, type ApiResult } from "./api.ts";
import { portalPath } from "./portal-path.ts";
import { retryDisposition } from "./protocol.ts";
import { decodeWire } from "./wire-json.ts";
import { AuthSession, LoginStart, type SessionUser } from "./contract.ts";
import { disconnectSharedPortalSocket } from "./workroom-socket.ts";

const PKCE_KEY = "symmetry:pkce";
const DEFAULT_RETURN = "/portal/workrooms";
let logoutInflight: Promise<ApiResult<void>> | null = null;
/** Entra's token endpoint response; not part of the Symmetry contract. */
const TokenResponse = v.object({ id_token: v.pipe(v.string(), v.minLength(1), v.maxLength(16_384)) });

const PendingLogin = v.object({
  verifier: v.string(),
  state: v.string(),
  tokenEndpoint: v.string(),
  clientId: v.string(),
  redirectUri: v.string(),
  returnTo: v.string(),
});

function base64url(bytes: Uint8Array): string {
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export async function pkcePair(): Promise<{ verifier: string; challenge: string }> {
  const verifier = base64url(crypto.getRandomValues(new Uint8Array(32)));
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier));
  return { verifier, challenge: base64url(new Uint8Array(digest)) };
}

/** The normalized return path when it stays under `/portal/` on this origin (the server re-validates). */
function safeReturnTo(path: string | null): string {
  return (path === null ? null : portalPath(path)) ?? DEFAULT_RETURN;
}

/** Keeps the session's CSRF token for later writes and hands the user to the shell. */
function openSession(result: ApiResult<v.InferOutput<typeof AuthSession>>): ApiResult<SessionUser> {
  if (!result.ok) {
    setCsrfToken(null);
    return result;
  }
  if (result.data.group_revalidation_required === true) {
    setCsrfToken(null);
    const body = { error: "group_revalidation_required" };
    return { ok: false, error: { kind: "http", status: 403, body, retry: retryDisposition(body) } };
  }
  setCsrfToken(result.data.csrf_token);
  return { ok: true, data: result.data.user };
}

export function isSessionInvalidError(error: ApiError): boolean {
  return (error.kind === "http" && error.status === 401) || isGroupRevalidationError(error);
}

export async function loadSession(signal?: AbortSignal): Promise<ApiResult<SessionUser>> {
  return openSession(await requestJson(AuthSession, "/portal/api/session", signal === undefined ? {} : { signal }));
}

function isConfirmedSignOut(result: ApiResult<void>): boolean {
  return result.ok || (result.error.kind === "http" && result.error.status === 401);
}

/**
 * Revokes the current portal session on Control. Only `2xx` and `401` (already signed out)
 * confirm revocation and navigate to `/portal/login`; network, `5xx`, or `403` failures leave
 * the operator on the page with the error result so they know the session cookie may still be active.
 * Concurrent callers share one in-flight request.
 */
export function logout(): Promise<ApiResult<void>> {
  if (logoutInflight !== null) return logoutInflight;
  const pending = (async (): Promise<ApiResult<void>> => {
    const result = await requestVoid("/portal/api/logout", { method: "POST" });
    if (!isConfirmedSignOut(result)) return result;
    setCsrfToken(null);
    disconnectSharedPortalSocket();
    window.location.assign("/portal/login");
    return { ok: true, data: undefined };
  })().finally(() => {
    if (logoutInflight === pending) logoutInflight = null;
  });
  logoutInflight = pending;
  return pending;
}

/** Starts the server login transaction and leaves for Entra; resolves only on failure. */
export async function startLogin(returnTo: string | null): Promise<ApiError> {
  const target = safeReturnTo(returnTo);
  const { verifier, challenge } = await pkcePair();
  const started = await requestJson(LoginStart, "/portal/api/auth/login/start", {
    method: "POST",
    body: { schema_version: "symmetry.v2.login_start_request", code_challenge: challenge, code_challenge_method: "S256", return_to: target },
  });
  if (!started.ok) return started.error;
  // Control builds the authorize URL (client, redirect, state, nonce, challenge); the code is redeemed
  // at the same authority's token endpoint with the same client and redirect.
  const authorize = new URL(started.data.authorize_url);
  sessionStorage.setItem(
    PKCE_KEY,
    JSON.stringify({
      verifier,
      state: started.data.state,
      tokenEndpoint: new URL(authorize.pathname.replace(/authorize$/, "token"), authorize.origin).href,
      clientId: authorize.searchParams.get("client_id"),
      redirectUri: authorize.searchParams.get("redirect_uri"),
      returnTo: target,
    }),
  );
  window.location.assign(authorize.href);
  return { kind: "aborted" };
}

export type CallbackError = ApiError | { readonly kind: "state_mismatch" } | { readonly kind: "provider"; readonly code: string };

/**
 * Redeems the authorization code with the stored verifier and opens the server session. Resolves the
 * validated return path stored with this login transaction.
 */
export async function completeLogin(search: URLSearchParams): Promise<{ ok: true; user: SessionUser; returnTo: string } | { ok: false; error: CallbackError }> {
  const raw = sessionStorage.getItem(PKCE_KEY);
  sessionStorage.removeItem(PKCE_KEY);
  const providerError = search.get("error");
  if (providerError !== null) return { ok: false, error: { kind: "provider", code: providerError.slice(0, 64) } };
  const pending = raw === null ? null : decodeWire(PendingLogin, raw);
  const code = search.get("code");
  if (pending === null || !pending.ok || code === null || search.get("state") !== pending.data.state) {
    return { ok: false, error: { kind: "state_mismatch" } };
  }
  const login = pending.data;
  const token = await requestJson(TokenResponse, login.tokenEndpoint, {
    method: "POST",
    credentials: "omit",
    form: new URLSearchParams({
      client_id: login.clientId,
      grant_type: "authorization_code",
      code,
      redirect_uri: login.redirectUri,
      code_verifier: login.verifier,
    }),
  });
  if (!token.ok) return { ok: false, error: token.error };
  const session = openSession(
    await requestJson(AuthSession, "/portal/api/auth/session", {
      method: "POST",
      body: { schema_version: "symmetry.v2.login_session_request", state: login.state, id_token: token.data.id_token },
    }),
  );
  if (!session.ok) return { ok: false, error: session.error };
  return { ok: true, user: session.data, returnTo: safeReturnTo(login.returnTo) };
}
