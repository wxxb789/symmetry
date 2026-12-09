import assert from "node:assert/strict";
import test from "node:test";
import { authConfig, completeLogin, redeemCode } from "./api.ts";
import { finishLogin, handlePageLoad, stateKey, verifierKey } from "./main.ts";

const tenantId = "11111111-2222-3333-4444-555555555555";
const validIdToken = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.signature";
const validAuthConfig = {
  schema_version: "symmetry.v2.auth_config",
  authority_url: `https://login.microsoftonline.com/${tenantId}/v2.0`,
  client_id: tenantId,
  tenant_id: tenantId,
  browser_scopes: ["openid", "profile", "email"],
  enroll_scope: `api://${tenantId}/Instance.Enroll`,
};
const validSession = {
  schema_version: "symmetry.v2.auth_session",
  user: {
    id: "0193ad10-1234-7abc-8def-0123456789ab",
    display_name: "Engineer",
  },
  expires_at: "2026-12-16T14:06:02Z",
  csrf_token: "abcdefghijklmnopqrstuvwxyz012345",
};

test("redeemCode posts PKCE verifier to the absolute tenant token endpoint and completes login", async () => {
  const originalFetch = globalThis.fetch;
  const originalLocation = globalThis.location;
  const calls: Array<{ url: string; method: string; body: string }> = [];

  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: { origin: "http://localhost:4000" },
  });
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    const body = init?.body ? String(init.body) : "";
    calls.push({ url, method: init?.method ?? "GET", body });

    if (url === "/api/v2/auth/config") {
      return new Response(JSON.stringify(validAuthConfig), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    }
    if (url === `https://login.microsoftonline.com/${tenantId}/oauth2/v2.0/token`) {
      return new Response(JSON.stringify({ id_token: validIdToken }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    }
    if (url === "/portal/api/auth/session") {
      return new Response(JSON.stringify(validSession), {
        status: 201,
        headers: { "content-type": "application/json" },
      });
    }
    throw new Error(`unexpected fetch destination: ${url}`);
  }) as typeof fetch;

  try {
    const config = await authConfig();
    const idToken = await redeemCode(config, "auth-code-123", "pkce-verifier-xyz");
    assert.equal(idToken, validIdToken);

    const session = await completeLogin("abcdefghijklmnopqrstuvwxyz012345", idToken);
    assert.equal(session.user.display_name, "Engineer");
    assert.equal(session.user.email, undefined);

    assert.equal(calls.length, 3);
    assert.equal(calls[1]?.url, `https://login.microsoftonline.com/${tenantId}/oauth2/v2.0/token`);
    const params = new URLSearchParams(calls[1]?.body ?? "");
    assert.equal(params.get("code"), "auth-code-123");
    assert.equal(params.get("code_verifier"), "pkce-verifier-xyz");
    assert.equal(params.get("redirect_uri"), "http://localhost:4000/portal/auth/callback");
    assert.equal(params.get("client_id"), tenantId);
  } finally {
    globalThis.fetch = originalFetch;
    Object.defineProperty(globalThis, "location", { configurable: true, value: originalLocation });
  }
});

test("api decoder rejects unknown properties and streaming payloads above 1 MiB", async () => {
  const originalFetch = globalThis.fetch;

  globalThis.fetch = (async (): Promise<Response> =>
    new Response(JSON.stringify({ ...validAuthConfig, extra_field: true }), {
      status: 200,
      headers: { "content-type": "application/json" },
    })) as typeof fetch;

  try {
    await assert.rejects(() => authConfig(), /contract_invalid:auth-config/);

    let chunksRead = 0;
    globalThis.fetch = (async (): Promise<Response> => {
      const stream = new ReadableStream<Uint8Array>({
        pull(controller) {
          chunksRead += 1;
          if (chunksRead <= 10) {
            controller.enqueue(new Uint8Array(200_000).fill(0x20));
          } else {
            controller.close();
          }
        },
      });
      return new Response(stream, { status: 200, headers: { "content-type": "application/json" } });
    }) as typeof fetch;

    await assert.rejects(() => authConfig(), /malformed_wire_json:payload_too_large/);
    assert.ok(chunksRead < 10, `expected streaming abort before full consumption, read ${chunksRead} chunks`);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

const installBrowserGlobals = (pathname: string, search: string) => {
  const storage = new Map<string, string>();
  const replacedPaths: string[] = [];

  const originalLocation = globalThis.location;
  const originalSessionStorage = globalThis.sessionStorage;
  const originalHistory = globalThis.history;

  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: { origin: "http://localhost:4000", pathname, search },
  });
  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    value: {
      getItem: (key: string) => storage.get(key) ?? null,
      setItem: (key: string, value: string) => {
        storage.set(key, value);
      },
      removeItem: (key: string) => {
        storage.delete(key);
      },
    },
  });
  Object.defineProperty(globalThis, "history", {
    configurable: true,
    value: {
      replaceState: (_data: unknown, _unused: string, url?: string | URL | null) => {
        replacedPaths.push(String(url ?? ""));
      },
    },
  });

  return {
    storage,
    replacedPaths,
    restore: () => {
      Object.defineProperty(globalThis, "location", { configurable: true, value: originalLocation });
      Object.defineProperty(globalThis, "sessionStorage", { configurable: true, value: originalSessionStorage });
      Object.defineProperty(globalThis, "history", { configurable: true, value: originalHistory });
    },
  };
};

test("finishLogin callback redeems code at Entra and posts id_token to Control session", async () => {
  const originalFetch = globalThis.fetch;
  const env = installBrowserGlobals("/portal/auth/callback", "?code=cb-code-99&state=expected-state-token-0123456789ab");
  env.storage.set(verifierKey, "pkce-verifier-from-storage");
  env.storage.set(stateKey, "expected-state-token-0123456789ab");

  const calls: Array<{ url: string; method: string; body: string }> = [];
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    calls.push({ url, method: init?.method ?? "GET", body: init?.body ? String(init.body) : "" });

    if (url === "/api/v2/auth/config") {
      return new Response(JSON.stringify(validAuthConfig), { status: 200, headers: { "content-type": "application/json" } });
    }
    if (url === `https://login.microsoftonline.com/${tenantId}/oauth2/v2.0/token`) {
      return new Response(JSON.stringify({ id_token: validIdToken }), { status: 200, headers: { "content-type": "application/json" } });
    }
    if (url === "/portal/api/auth/session") {
      return new Response(JSON.stringify(validSession), { status: 201, headers: { "content-type": "application/json" } });
    }
    if (url === "/portal/api/session") {
      return new Response(JSON.stringify(validSession), { status: 200, headers: { "content-type": "application/json" } });
    }
    throw new Error(`unexpected fetch destination: ${url}`);
  }) as typeof fetch;

  try {
    await handlePageLoad();

    assert.equal(calls[0]?.url, "/api/v2/auth/config");
    assert.equal(calls[1]?.url, `https://login.microsoftonline.com/${tenantId}/oauth2/v2.0/token`);
    const tokenParams = new URLSearchParams(calls[1]?.body ?? "");
    assert.equal(tokenParams.get("code"), "cb-code-99");
    assert.equal(tokenParams.get("code_verifier"), "pkce-verifier-from-storage");
    assert.equal(tokenParams.get("redirect_uri"), "http://localhost:4000/portal/auth/callback");

    assert.equal(calls[2]?.url, "/portal/api/auth/session");
    assert.equal(calls[2]?.method, "POST");
    const sessionBody = JSON.parse(calls[2]?.body ?? "{}") as { state?: string; id_token?: string };
    assert.equal(sessionBody.state, "expected-state-token-0123456789ab");
    assert.equal(sessionBody.id_token, validIdToken);
    assert.deepEqual(env.replacedPaths, ["/portal"]);
    assert.equal(env.storage.has(verifierKey), false);
    assert.equal(env.storage.has(stateKey), false);
  } finally {
    globalThis.fetch = originalFetch;
    env.restore();
  }
});

test("finishLogin rejects mismatched state with zero network calls", async () => {
  const originalFetch = globalThis.fetch;
  const env = installBrowserGlobals("/portal/auth/callback", "?code=cb-code-99&state=tampered-state");
  env.storage.set(verifierKey, "pkce-verifier-from-storage");
  env.storage.set(stateKey, "expected-state-token-0123456789ab");

  let fetchCount = 0;
  globalThis.fetch = (async (): Promise<Response> => {
    fetchCount += 1;
    throw new Error("mismatched state must never redeem code or contact Control");
  }) as typeof fetch;

  try {
    await assert.rejects(() => finishLogin("cb-code-99", "tampered-state"), /state mismatch/);
    assert.equal(fetchCount, 0);
    assert.equal(env.storage.has(verifierKey), false);
    assert.equal(env.storage.has(stateKey), false);
  } finally {
    globalThis.fetch = originalFetch;
    env.restore();
  }
});
