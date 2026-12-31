import { beforeEach, describe, expect, it } from "vitest";
import { stubBrowserGlobals, type BrowserGlobals } from "../test-support/browser-globals.ts";
import { json, stubFetch } from "../test-support/http.ts";
import { authSession, CSRF_TOKEN } from "../test-support/portal.ts";
import { AT, USER } from "../test-support/wire.ts";
import { requestVoid, setCsrfToken } from "./api.ts";
import { completeLogin, isSessionInvalidError, loadSession, logout, startLogin } from "./auth.ts";
import { sharedPortalSocket } from "./workroom-socket.ts";

const STATE = "s".repeat(43);
const AUTHORITY = "https://login.microsoftonline.com/00000000-0000-4000-8000-000000000001";
const TOKEN_URL = `${AUTHORITY}/oauth2/v2.0/token`;
const REDIRECT = "https://symmetry.example/portal/auth/callback";
const AUTHORIZE_QUERY = String(new URLSearchParams({ client_id: "client-1", redirect_uri: REDIRECT, state: STATE }));
const AUTHORIZE = `${AUTHORITY}/oauth2/v2.0/authorize?${AUTHORIZE_QUERY}`;
const ID_TOKEN = `${"h".repeat(30)}.${"p".repeat(30)}.${"s".repeat(30)}`;
const DEFAULT_RETURN = "/portal/workrooms";

const loginStarted = (authorizeUrl = AUTHORIZE) => () =>
  json({ schema_version: "symmetry.v2.login_start_response", state: STATE, authorize_url: authorizeUrl, expires_at: AT }, 201);

const callback = () => new URLSearchParams({ code: "code-1", state: STATE });

/** Whether a same-origin write still carries a CSRF token. */
async function csrfSent(): Promise<string | null | undefined> {
  const { calls } = stubFetch();
  await requestVoid("/portal/api/probe");
  return calls[0]?.headers.get("x-symmetry-csrf");
}

let browser: BrowserGlobals;
beforeEach(() => {
  browser = stubBrowserGlobals();
});

describe("PKCE login", () => {
  it("sends an S256 challenge to Control and redeems the code at the authority it was sent to", async () => {
    const { calls } = stubFetch({
      "POST /portal/api/auth/login/start": loginStarted(),
      [`POST ${TOKEN_URL}`]: { id_token: ID_TOKEN },
      "POST /portal/api/auth/session": authSession(),
    });

    expect(await startLogin("/portal/workrooms/w1")).toEqual({ kind: "aborted" });
    expect(browser.assigned).toEqual([AUTHORIZE]);
    expect(await completeLogin(callback())).toEqual({ ok: true, user: USER, returnTo: "/portal/workrooms/w1" });

    const [start, token, session] = calls;
    const { code_challenge: challenge, ...startBody } = (start?.body ?? {}) as Record<string, string>;
    expect(startBody).toEqual({ schema_version: "symmetry.v2.login_start_request", code_challenge_method: "S256", return_to: "/portal/workrooms/w1" });

    const { code_verifier: verifier, ...tokenBody } = (token?.body ?? {}) as Record<string, string>;
    expect(tokenBody).toEqual({ client_id: "client-1", grant_type: "authorization_code", code: "code-1", redirect_uri: REDIRECT });
    expect(token?.credentials).toBe("omit");
    const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier));
    expect(challenge).toBe(Buffer.from(digest).toString("base64url"));

    expect(session?.body).toEqual({ schema_version: "symmetry.v2.login_session_request", state: STATE, id_token: ID_TOKEN });
    expect(await csrfSent()).toBe(CSRF_TOKEN);
  });

  it.each([
    ["another origin", `https://evil.example/oauth2/v2.0/authorize?${AUTHORIZE_QUERY}`],
    ["a look-alike origin", `https://login.microsoftonline.com.evil.example/oauth2/v2.0/authorize?${AUTHORIZE_QUERY}`],
    ["a non-authorize path", `${AUTHORITY}/oauth2/v2.0/logout?${AUTHORIZE_QUERY}`],
    ["no client_id", `${AUTHORITY}/oauth2/v2.0/authorize?redirect_uri=${encodeURIComponent(REDIRECT)}`],
    ["no redirect_uri", `${AUTHORITY}/oauth2/v2.0/authorize?client_id=client-1`],
  ])("rejects an authorize URL with %s without leaving the page", async (_name, url) => {
    stubFetch({ "POST /portal/api/auth/login/start": loginStarted(url) });
    expect(await startLogin(null)).toMatchObject({ kind: "wire" });
    expect(browser.assigned).toEqual([]);
  });

  it.each(["/portal/../outside", "/portal/%2e%2e/outside", "//evil.example/portal/x", "/\\evil.example/portal/x", "https://evil.example/portal/x"])(
    "never returns to %s",
    async (hostile) => {
      const { calls } = stubFetch({
        "POST /portal/api/auth/login/start": loginStarted(),
        [`POST ${TOKEN_URL}`]: { id_token: ID_TOKEN },
        "POST /portal/api/auth/session": authSession(),
      });
      await startLogin(hostile);
      expect(calls[0]?.body).toMatchObject({ return_to: DEFAULT_RETURN });

      // The stored login transaction is re-checked: tamper with it between the two legs.
      for (const [key, value] of browser.session) browser.session.set(key, JSON.stringify({ ...(JSON.parse(value) as object), returnTo: hostile }));
      expect(await completeLogin(callback())).toMatchObject({ ok: true, returnTo: DEFAULT_RETURN });
    },
  );
});

describe("session load", () => {
  it.each([undefined, false])("keeps the session when group_revalidation_required is %s", async (flag) => {
    const { calls } = stubFetch({ "GET /portal/api/session": authSession(flag === undefined ? {} : { group_revalidation_required: flag }) });
    expect(await loadSession()).toEqual({ ok: true, data: USER });
    expect(calls.map((call) => `${call.method} ${call.url}`)).toEqual(["GET /portal/api/session"]);
    expect(await csrfSent()).toBe(CSRF_TOKEN);
  });

  it("treats a session flagged for group revalidation as invalid and drops the CSRF token", async () => {
    stubFetch({ "GET /portal/api/session": authSession({ group_revalidation_required: true }) });
    setCsrfToken(CSRF_TOKEN);
    const result = await loadSession();
    expect(!result.ok && isSessionInvalidError(result.error)).toBe(true);
    expect(await csrfSent()).toBeNull();
  });
});

describe("logout", () => {
  it.each([204, 401])("tears the session down once Control answers %i", async (status) => {
    setCsrfToken(CSRF_TOKEN);
    const socket = sharedPortalSocket();
    const { calls } = stubFetch({ "POST /portal/api/logout": () => new Response(null, { status }) });

    expect(await logout()).toEqual({ ok: true, data: undefined });
    expect(calls[0]?.headers.get("x-symmetry-csrf")).toBe(CSRF_TOKEN);
    expect(browser.assigned).toEqual(["/portal/login"]);
    expect(sharedPortalSocket()).not.toBe(socket);
    expect(await csrfSent()).toBeNull();
  });

  it.each([
    ["403", () => json({ error: "invalid_csrf" }, 403), { kind: "http", status: 403 }],
    ["502", () => json({ error: "bad_gateway" }, 502), { kind: "http", status: 502 }],
    ["a network failure", () => Promise.reject(new TypeError("offline")), { kind: "network" }],
  ])("keeps the session, socket and page on %s", async (_name, reply, error) => {
    setCsrfToken(CSRF_TOKEN);
    const socket = sharedPortalSocket();
    stubFetch({ "POST /portal/api/logout": reply });

    expect(await logout()).toMatchObject({ ok: false, error });
    expect(browser.assigned).toEqual([]);
    expect(sharedPortalSocket()).toBe(socket);
    expect(await csrfSent()).toBe(CSRF_TOKEN);
  });

  it("shares one request and one result between concurrent callers", async () => {
    const held = Promise.withResolvers<Response>();
    const { calls } = stubFetch({ "POST /portal/api/logout": () => held.promise });
    const first = logout();
    const second = logout();
    expect(second).toBe(first);
    held.resolve(new Response(null, { status: 204 }));
    await first;
    expect(calls).toHaveLength(1);
    expect(browser.assigned).toEqual(["/portal/login"]);
  });
});
