import { parseWireJson } from "../../contracts/ts/wire-json.ts";

export type AuthConfig = {
  schema_version: string;
  authority_url: string;
  client_id: string;
  tenant_id: string;
  browser_scopes: string[];
  enroll_scope: string;
  jwks_url?: string;
};

export type LoginStartResponse = {
  schema_version: string;
  state: string;
  authorize_url: string;
  expires_at: string;
};

export type AuthSession = {
  schema_version: string;
  user: { id: string; email: string; display_name: string };
  expires_at: string;
  csrf_token: string;
};

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const timestamp = /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,6})?Z$/;
const authority = /^https:\/\/login[.]microsoftonline[.]com\/[0-9a-f-]{36}\/v2[.]0$/;
const enrollScope = /^api:\/\/[0-9a-f-]{36}\/Instance[.]Enroll$/;
const tokenShape = /^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$/;

const isObject = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === "object" && !Array.isArray(value);

const isString = (value: unknown): value is string => typeof value === "string";

const isBoundedString = (value: unknown, min: number, max: number): value is string =>
  isString(value) && value.length >= min && value.length <= max;

const contractViolation = (name: string): never => {
  throw new Error(`contract_invalid:${name}`);
};

const requireStrings = (value: unknown, name: string): string[] => {
  if (!Array.isArray(value) || !value.every(isString)) return contractViolation(name);
  return value;
};

const decodeAuthConfig = (value: unknown): AuthConfig => {
  if (!isObject(value)) return contractViolation("auth-config");
  if (value["schema_version"] !== "symmetry.v2.auth_config") return contractViolation("auth-config");
  if (!isString(value["authority_url"]) || !authority.test(value["authority_url"])) return contractViolation("auth-config");
  if (!isString(value["client_id"]) || !uuid.test(value["client_id"])) return contractViolation("auth-config");
  if (!isString(value["tenant_id"]) || !uuid.test(value["tenant_id"])) return contractViolation("auth-config");
  if (!isString(value["enroll_scope"]) || !enrollScope.test(value["enroll_scope"])) return contractViolation("auth-config");

  const scopes = requireStrings(value["browser_scopes"], "auth-config");
  if (scopes.length < 1 || scopes.length > 3 || new Set(scopes).size !== scopes.length) {
    return contractViolation("auth-config");
  }
  if (!scopes.every((scope) => ["openid", "profile", "email"].includes(scope))) return contractViolation("auth-config");

  const jwks = value["jwks_url"];
  if (jwks !== undefined && (!isString(jwks) || jwks.length > 512 || !jwks.startsWith("https://"))) {
    return contractViolation("auth-config");
  }

  return {
    schema_version: "symmetry.v2.auth_config",
    authority_url: value["authority_url"],
    client_id: value["client_id"],
    tenant_id: value["tenant_id"],
    browser_scopes: scopes,
    enroll_scope: value["enroll_scope"],
    ...(jwks === undefined ? {} : { jwks_url: jwks }),
  };
};

const decodeLoginStartResponse = (value: unknown): LoginStartResponse => {
  if (!isObject(value)) return contractViolation("login-start-response");
  if (value["schema_version"] !== "symmetry.v2.login_start_response") return contractViolation("login-start-response");
  if (!isString(value["state"]) || !/^[A-Za-z0-9_-]{32,128}$/.test(value["state"])) {
    return contractViolation("login-start-response");
  }
  if (
    !isBoundedString(value["authorize_url"], 1, 2048) ||
    !value["authorize_url"].startsWith("https://login.microsoftonline.com/")
  ) {
    return contractViolation("login-start-response");
  }
  if (!isString(value["expires_at"]) || !timestamp.test(value["expires_at"])) {
    return contractViolation("login-start-response");
  }

  return {
    schema_version: "symmetry.v2.login_start_response",
    state: value["state"],
    authorize_url: value["authorize_url"],
    expires_at: value["expires_at"],
  };
};

const decodeAuthSession = (value: unknown): AuthSession => {
  if (!isObject(value)) return contractViolation("auth-session");
  if (value["schema_version"] !== "symmetry.v2.auth_session") return contractViolation("auth-session");
  if (!isString(value["expires_at"]) || !timestamp.test(value["expires_at"])) return contractViolation("auth-session");
  if (!isString(value["csrf_token"]) || !/^[A-Za-z0-9_-]{32,128}$/.test(value["csrf_token"])) {
    return contractViolation("auth-session");
  }

  const user = value["user"];
  if (!isObject(user)) return contractViolation("auth-session");
  if (!isString(user["id"]) || !uuid.test(user["id"])) return contractViolation("auth-session");
  if (!isBoundedString(user["email"], 3, 320)) return contractViolation("auth-session");
  if (!isBoundedString(user["display_name"], 1, 200)) return contractViolation("auth-session");

  return {
    schema_version: "symmetry.v2.auth_session",
    user: { id: user["id"], email: user["email"], display_name: user["display_name"] },
    expires_at: value["expires_at"],
    csrf_token: value["csrf_token"],
  };
};

const readWire = async (response: Response): Promise<unknown> => {
  const parsed = parseWireJson(new Uint8Array(await response.arrayBuffer()));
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
  json(await fetch("/api/v2/auth/config", { headers: { accept: "application/json" } }), decodeAuthConfig);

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
    decodeLoginStartResponse,
  );

export const redeemCode = async (config: AuthConfig, code: string, verifier: string): Promise<string> => {
  const issuerBase = config.authority_url.replace(/\/v2\.0$/, "");
  const response = await fetch(`/oauth2/v2.0/token`, {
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
  if (!isObject(payload)) throw new Error("contract_invalid:entra_token_response");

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
    decodeAuthSession,
  );

export const currentSession = async (): Promise<AuthSession | null> => {
  const response = await fetch("/portal/api/session", { headers: { accept: "application/json" } });
  if (response.status === 401 || response.status === 403) return null;
  return json(response, decodeAuthSession);
};
