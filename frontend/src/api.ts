export type AuthConfig = {
  schema_version: string;
  authority_url: string;
  client_id: string;
  tenant_id: string;
  browser_scopes: string[];
  enroll_scope: string;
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

const json = async <T>(response: Response): Promise<T> => {
  const body = (await response.json()) as unknown;
  if (!response.ok) {
    const detail = typeof body === "object" && body !== null ? JSON.stringify(body) : String(body);
    throw new Error(`${response.status}: ${detail}`);
  }
  return body as T;
};

export const authConfig = async (): Promise<AuthConfig> =>
  json<AuthConfig>(await fetch("/api/v2/auth/config", { headers: { accept: "application/json" } }));

export const startLogin = async (codeChallenge: string, returnTo: string): Promise<LoginStartResponse> =>
  json<LoginStartResponse>(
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
  );

export const redeemCode = async (config: AuthConfig, code: string, verifier: string): Promise<string> => {
  const authority = config.authority_url.replace(/\/v2\.0$/, "");
  const response = await fetch(`${authority}/oauth2/v2.0/token`, {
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

  const payload = (await response.json()) as { id_token?: string; error?: string; error_description?: string };
  if (!response.ok || !payload.id_token) {
    throw new Error(payload.error_description ?? payload.error ?? "token exchange failed");
  }
  return payload.id_token;
};

export const completeLogin = async (state: string, idToken: string): Promise<AuthSession> =>
  json<AuthSession>(
    await fetch("/portal/api/auth/session", {
      method: "POST",
      headers: { "content-type": "application/json", accept: "application/json" },
      body: JSON.stringify({
        schema_version: "symmetry.v2.login_session_request",
        state,
        id_token: idToken,
      }),
    }),
  );

export const currentSession = async (): Promise<AuthSession | null> => {
  const response = await fetch("/portal/api/session", { headers: { accept: "application/json" } });
  if (response.status === 401 || response.status === 403) return null;
  return json<AuthSession>(response);
};
