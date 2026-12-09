import assert from "node:assert/strict";
import test from "node:test";
import { authConfig, completeLogin, redeemCode } from "./api.ts";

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
