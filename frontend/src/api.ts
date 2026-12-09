import { decodeEnvelope, type AuthConfig, type AuthSession, type LoginStartResponse } from "../../contracts/ts/envelopes.ts";
import { isWireObject, parseWireJson } from "../../contracts/ts/wire-json.ts";

export type { AuthConfig, AuthSession, LoginStartResponse };

const maxWireBytes = 1_048_576;
const tokenShape = /^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$/;

const isString = (value: unknown): value is string => typeof value === "string";

const readBoundedBytes = async (response: Response): Promise<Uint8Array> => {
  const declared = response.headers.get("content-length");
  if (declared !== null) {
    const length = Number(declared);
    if (Number.isFinite(length) && length > maxWireBytes) {
      await response.body?.cancel();
      throw new Error("malformed_wire_json:payload_too_large");
    }
  }

  if (!response.body) {
    const bytes = new Uint8Array(await response.arrayBuffer());
    if (bytes.length > maxWireBytes) throw new Error("malformed_wire_json:payload_too_large");
    return bytes;
  }

  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > maxWireBytes) {
      await reader.cancel();
      throw new Error("malformed_wire_json:payload_too_large");
    }
    chunks.push(value);
  }

  const combined = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    combined.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return combined;
};

const readWire = async (response: Response): Promise<unknown> => {
  const parsed = parseWireJson(await readBoundedBytes(response));
  if (!parsed.ok) throw new Error(`malformed_wire_json:${parsed.code}`);
  return parsed.value;
};

const json = async <T>(response: Response, decode: (value: unknown) => T): Promise<T> => {
  const body = await readWire(response);
  if (!response.ok) {
    const detail = typeof body === "object" && body !== null ? JSON.stringify(body) : String(body);
    throw new Error(`${response.status}: ${detail}`);
  }
  return decode(body);
};

export const authConfig = async (): Promise<AuthConfig> =>
  json(await fetch("/api/v2/auth/config", { headers: { accept: "application/json" } }), (value) =>
    decodeEnvelope("auth-config", value),
  );

export const startLogin = async (codeChallenge: string, returnTo: string): Promise<LoginStartResponse> =>
  json(
    await fetch("/portal/api/auth/login/start", {
      method: "POST",
      headers: { "content-type": "application/json", accept: "application/json" },
      body: JSON.stringify({
        schema_version: "symmetry.v2.login_start_request",
        code_challenge: codeChallenge,
        code_challenge_method: "S256",
        return_to: returnTo,
      }),
    }),
    (value) => decodeEnvelope("login-start-response", value),
  );

export const redeemCode = async (config: AuthConfig, code: string, verifier: string): Promise<string> => {
  const issuerBase = config.authority_url.replace(/\/v2\.0$/, "");
  const response = await fetch(`${issuerBase}/oauth2/v2.0/token`, {
    method: "POST",
    headers: { "content-type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({
      client_id: config.client_id,
      grant_type: "authorization_code",
      code,
      redirect_uri: `${location.origin}/portal/auth/callback`,
      code_verifier: verifier,
      scope: config.browser_scopes.join(" "),
    }),
  });

  const payload = await readWire(response);
  if (!isWireObject(payload)) throw new Error("contract_invalid:entra_token_response");

  const idToken = payload["id_token"];
  const error = payload["error"];
  const description = payload["error_description"];

  if (!response.ok || !isString(idToken) || !tokenShape.test(idToken)) {
    const message = isString(description) ? description : isString(error) ? error : "token exchange failed";
    throw new Error(message);
  }
  return idToken;
};

export const completeLogin = async (state: string, idToken: string): Promise<AuthSession> =>
  json(
    await fetch("/portal/api/auth/session", {
      method: "POST",
      headers: { "content-type": "application/json", accept: "application/json" },
      body: JSON.stringify({
        schema_version: "symmetry.v2.login_session_request",
        state,
        id_token: idToken,
      }),
    }),
    (value) => decodeEnvelope("auth-session", value),
  );

export const currentSession = async (): Promise<AuthSession | null> => {
  const response = await fetch("/portal/api/session", { headers: { accept: "application/json" } });
  if (response.status === 401 || response.status === 403) return null;
  return json(response, (value) => decodeEnvelope("auth-session", value));
};
