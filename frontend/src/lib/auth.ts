// Browser sign-in: server-bound login transaction + Entra PKCE (architecture-and-auth.md §3.2).
// Only the PKCE code_verifier and the transaction state live in sessionStorage, and
// only between the redirect out and the callback; the session itself is the
// HttpOnly `__Host-sym_sess` cookie, never visible to script.
import * as v from "valibot";
import { requestJson, setCsrfToken, type ApiError, type ApiResult } from "./api.ts";
import { scanWireJson } from "./wire-json.ts";
import { LoginStart, SessionUser, TokenResponse } from "./wire-schemas.ts";

const PKCE_KEY = "symmetry:pkce";
const PendingLogin = v.object({ verifier: v.string(), state: v.string(), tokenEndpoint: v.string(), clientId: v.string(), redirectUri: v.string() });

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

/** Relative, same-app return paths only (the server re-validates). */
export function safeReturnTo(path: string | null): string {
  return path !== null && path.startsWith("/portal/") && !path.startsWith("//") ? path : "/portal/workrooms";
}

export async function loadSession(signal?: AbortSignal): Promise<ApiResult<SessionUser>> {
  const result = await requestJson(SessionUser, "/portal/api/auth/session", signal === undefined ? {} : { signal });
  setCsrfToken(result.ok ? result.data.csrf_token : null);
  return result;
}

/** Starts the server login transaction and leaves for Entra; resolves only on failure. */
export async function startLogin(returnTo: string): Promise<ApiError> {
  const started = await requestJson(LoginStart, "/portal/api/auth/login/start", { method: "POST", body: { return_to: safeReturnTo(returnTo) } });
  if (!started.ok) return started.error;
  const { verifier, challenge } = await pkcePair();
  const authority = started.data.authority_url.replace(/\/+$/, "");
  sessionStorage.setItem(
    PKCE_KEY,
    JSON.stringify({ verifier, state: started.data.state, tokenEndpoint: `${authority}/oauth2/v2.0/token`, clientId: started.data.client_id, redirectUri: started.data.redirect_uri }),
  );
  const params = new URLSearchParams({
    client_id: started.data.client_id,
    response_type: "code",
    redirect_uri: started.data.redirect_uri,
    response_mode: "query",
    scope: "openid profile email",
    state: started.data.state,
    nonce: started.data.nonce,
    code_challenge: challenge,
    code_challenge_method: "S256",
  });
  window.location.assign(`${authority}/oauth2/v2.0/authorize?${params.toString()}`);
  return { kind: "aborted" };
}

export type CallbackError = ApiError | { readonly kind: "state_mismatch" } | { readonly kind: "provider"; readonly code: string };

/** Redeems the authorization code with the stored verifier and opens the server session. */
export async function completeLogin(search: URLSearchParams): Promise<{ ok: true; user: SessionUser } | { ok: false; error: CallbackError }> {
  const raw = sessionStorage.getItem(PKCE_KEY);
  sessionStorage.removeItem(PKCE_KEY);
  const providerError = search.get("error");
  if (providerError !== null) return { ok: false, error: { kind: "provider", code: providerError.slice(0, 64) } };
  const stored = raw === null ? null : scanWireJson(raw);
  const pending = stored === null || !stored.ok ? null : v.safeParse(PendingLogin, stored.data);
  const code = search.get("code");
  if (pending === null || !pending.success || code === null || search.get("state") !== pending.output.state) {
    return { ok: false, error: { kind: "state_mismatch" } };
  }
  const login = pending.output;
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
  const session = await requestJson(SessionUser, "/portal/api/auth/session", { method: "POST", body: { state: login.state, id_token: token.data.id_token } });
  if (!session.ok) return { ok: false, error: session.error };
  setCsrfToken(session.data.csrf_token);
  return { ok: true, user: session.data };
}

export async function logout(): Promise<void> {
  await requestJson(v.unknown(), "/portal/api/auth/logout", { method: "POST" });
  setCsrfToken(null);
}
