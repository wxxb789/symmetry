import { afterEach, describe, expect, it, vi } from "vitest";
import { onGroupRevalidationRequired, requestJson, setCsrfToken } from "./api.ts";
import { completeLogin, isSessionInvalidError, loadSession, logout, startLogin } from "./auth.ts";
import { sharedPortalSocket } from "./workroom-socket.ts";
import * as v from "valibot";

const STATE = "s".repeat(43);
const CSRF = "c".repeat(43);
const AUTHORITY = "https://login.microsoftonline.com/00000000-0000-4000-8000-000000000001";
const REDIRECT = "https://symmetry.example/portal/auth/callback";

type Call = { readonly url: string; readonly method: string; readonly body: unknown; readonly csrf?: string };

/** Routes requests by URL and records each one with its decoded body. */
function stubFetch(routes: Record<string, () => Response>): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal("fetch", (url: string, init: RequestInit = {}) => {
    const raw = init.body;
    const body: unknown = typeof raw === "string" ? JSON.parse(raw) : raw instanceof URLSearchParams ? Object.fromEntries(raw) : null;
    const csrf = new Headers(init.headers).get("x-symmetry-csrf");
    calls.push({ url, method: init.method ?? "GET", body, ...(csrf === null ? {} : { csrf }) });
    const route = routes[url];
    return Promise.resolve(route === undefined ? new Response(null, { status: 404 }) : route());
  });
  return calls;
}

function stubBrowser(): { assigned: string[] } {
  const store = new Map<string, string>();
  const assigned: string[] = [];
  vi.stubGlobal("sessionStorage", {
    getItem: (key: string) => store.get(key) ?? null,
    setItem: (key: string, value: string) => store.set(key, value),
    removeItem: (key: string) => store.delete(key),
  });
  vi.stubGlobal("window", { location: { origin: "https://symmetry.example", assign: (url: string) => assigned.push(url) } });
  return { assigned };
}

const json = (body: unknown, status = 200): Response => new Response(JSON.stringify(body), { status });
const authSession = {
  schema_version: "symmetry.v2.auth_session",
  expires_at: "2026-12-10T00:00:00Z",
  csrf_token: CSRF,
  user: { id: "00000000-0000-4000-8000-000000000002", display_name: "Han" },
};

afterEach(() => {
  setCsrfToken(null);
  vi.unstubAllGlobals();
});

describe("auth against the v2 Control contracts", () => {
  it("starts a PKCE login, follows Control's authorize URL and redeems the code at the same authority", async () => {
    const { assigned } = stubBrowser();
    const authorize = `${AUTHORITY}/oauth2/v2.0/authorize?${new URLSearchParams({ client_id: "client-1", redirect_uri: REDIRECT, state: STATE }).toString()}`;
    const calls = stubFetch({
      "/portal/api/auth/login/start": () => json({ schema_version: "symmetry.v2.login_start_response", state: STATE, authorize_url: authorize, expires_at: "2026-12-09T00:05:00Z" }, 201),
      [`${AUTHORITY}/oauth2/v2.0/token`]: () => json({ id_token: "header.payload.signature" }),
      "/portal/api/auth/session": () => json(authSession, 201),
      "/portal/api/logout": () => json({}),
    });

    expect(await startLogin("/portal/workrooms/w1")).toEqual({ kind: "aborted" });
    const start = calls[0]?.body as Record<string, unknown>;
    expect(start).toMatchObject({ schema_version: "symmetry.v2.login_start_request", code_challenge_method: "S256", return_to: "/portal/workrooms/w1" });
    expect(start["code_challenge"]).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(assigned).toEqual([authorize]);

    const result = await completeLogin(new URLSearchParams({ code: "code-1", state: STATE }));
    expect(result).toEqual({ ok: true, user: authSession.user, returnTo: "/portal/workrooms/w1" });
    expect(calls[1]).toMatchObject({ url: `${AUTHORITY}/oauth2/v2.0/token`, method: "POST", body: { client_id: "client-1", grant_type: "authorization_code", code: "code-1", redirect_uri: REDIRECT } });
    expect(calls[2]).toEqual({
      url: "/portal/api/auth/session",
      method: "POST",
      body: { schema_version: "symmetry.v2.login_session_request", state: STATE, id_token: "header.payload.signature" },
    });
    // The session's CSRF token rides same-origin writes only, never the Entra token request.
    expect(calls[1]?.csrf).toBeUndefined();
    await requestJson(v.unknown(), "/portal/api/logout", { method: "POST" });
    expect(calls[3]).toMatchObject({ url: "/portal/api/logout", csrf: CSRF });
  });

  it("refuses an authorize URL outside Entra without leaving the page", async () => {
    const { assigned } = stubBrowser();
    stubFetch({
      "/portal/api/auth/login/start": () =>
        json({ schema_version: "symmetry.v2.login_start_response", state: STATE, authorize_url: `https://evil.example/oauth2/v2.0/authorize?client_id=x&redirect_uri=${REDIRECT}`, expires_at: "2026-12-09T00:05:00Z" }, 201),
    });
    expect((await startLogin(null)).kind).toBe("wire");
    expect(assigned).toEqual([]);
  });

  it("reads the current session from GET /portal/api/session", async () => {
    const calls = stubFetch({ "/portal/api/session": () => json(authSession) });
    expect(await loadSession()).toEqual({ ok: true, data: authSession.user });
    expect(calls).toEqual([{ url: "/portal/api/session", method: "GET", body: null }]);
  });

  it("treats group_revalidation_required: true on /portal/api/session as invalid and clears CSRF", async () => {
    const calls = stubFetch({
      "/portal/api/session": () => json({ ...authSession, group_revalidation_required: true }),
      "/portal/api/logout": () => new Response(null, { status: 204 }),
    });
    setCsrfToken(CSRF);
    const result = await loadSession();
    expect(result.ok).toBe(false);
    if (!result.ok) expect(isSessionInvalidError(result.error)).toBe(true);
    await requestJson(v.unknown(), "/portal/api/logout", { method: "POST" });
    expect(calls[1]?.csrf).toBeUndefined();
  });

  it("keeps the session valid when group_revalidation_required is false", async () => {
    stubFetch({ "/portal/api/session": () => json({ ...authSession, group_revalidation_required: false }) });
    expect(await loadSession()).toEqual({ ok: true, data: authSession.user });
  });

  it("notifies group-revalidation listeners on same-origin HTTP 403 group_revalidation_required", async () => {
    stubFetch({ "/portal/api/inbox": () => json({ error: "group_revalidation_required" }, 403) });
    let triggered = 0;
    const unsubscribe = onGroupRevalidationRequired(() => {
      triggered += 1;
    });
    const result = await requestJson(v.unknown(), "/portal/api/inbox");
    unsubscribe();
    expect(result.ok).toBe(false);
    if (!result.ok) expect(isSessionInvalidError(result.error)).toBe(true);
    expect(triggered).toBe(1);
  });

  it("logout posts with CSRF, clears CSRF, disconnects the shared socket, and navigates to /portal/login", async () => {
    const { assigned } = stubBrowser();
    const managed = sharedPortalSocket();
    const disconnectSpy = vi.spyOn(managed.socket, "disconnect").mockImplementation(() => undefined);
    setCsrfToken(CSRF);
    const calls = stubFetch({
      "/portal/api/logout": () => new Response(null, { status: 204 }),
      "/portal/api/probe": () => json({ ok: true }),
    });

    expect(await logout()).toEqual({ ok: true, data: undefined });

    expect(calls[0]).toEqual({ url: "/portal/api/logout", method: "POST", body: null, csrf: CSRF });
    expect(disconnectSpy).toHaveBeenCalledTimes(1);
    expect(assigned).toEqual(["/portal/login"]);
    await requestJson(v.unknown(), "/portal/api/probe", { method: "POST" });
    expect(calls[1]?.csrf).toBeUndefined();
  });

  it("logout treats HTTP 401 as already signed out and completes local teardown and navigation", async () => {
    const { assigned } = stubBrowser();
    const managed = sharedPortalSocket();
    const disconnectSpy = vi.spyOn(managed.socket, "disconnect").mockImplementation(() => undefined);
    setCsrfToken(CSRF);
    const calls = stubFetch({
      "/portal/api/logout": () => json({ error: "unauthorized" }, 401),
      "/portal/api/probe": () => json({ ok: true }),
    });

    expect(await logout()).toEqual({ ok: true, data: undefined });

    expect(calls[0]).toEqual({ url: "/portal/api/logout", method: "POST", body: null, csrf: CSRF });
    expect(disconnectSpy).toHaveBeenCalledTimes(1);
    expect(assigned).toEqual(["/portal/login"]);
    await requestJson(v.unknown(), "/portal/api/probe", { method: "POST" });
    expect(calls[1]?.csrf).toBeUndefined();
  });

  it("logout does NOT navigate or clear local state on HTTP 5xx, 403, or network failure", async () => {
    const { assigned } = stubBrowser();
    const managed = sharedPortalSocket();
    const disconnectSpy = vi.spyOn(managed.socket, "disconnect").mockImplementation(() => undefined);

    setCsrfToken(CSRF);
    const calls502 = stubFetch({
      "/portal/api/logout": () => json({ error: "bad_gateway" }, 502),
      "/portal/api/probe": () => json({ ok: true }),
    });
    const result502 = await logout();
    expect(result502).toEqual({ ok: false, error: { kind: "http", status: 502, body: { error: "bad_gateway" }, retry: null } });
    expect(assigned).toEqual([]);
    expect(disconnectSpy).not.toHaveBeenCalled();
    await requestJson(v.unknown(), "/portal/api/probe", { method: "POST" });
    expect(calls502[1]?.csrf).toBe(CSRF);

    stubFetch({ "/portal/api/logout": () => json({ error: "invalid_csrf" }, 403) });
    const result403 = await logout();
    expect(result403).toEqual({ ok: false, error: { kind: "http", status: 403, body: { error: "invalid_csrf" }, retry: null } });
    expect(assigned).toEqual([]);
    expect(disconnectSpy).not.toHaveBeenCalled();

    vi.stubGlobal("fetch", () => Promise.reject(new TypeError("offline")));
    const resultNet = await logout();
    expect(resultNet).toEqual({ ok: false, error: { kind: "network" } });
    expect(assigned).toEqual([]);
    expect(disconnectSpy).not.toHaveBeenCalled();
  });

  it("logout deduplicates concurrent in-flight calls into a single POST", async () => {
    const { assigned } = stubBrowser();
    const deferred = Promise.withResolvers<Response>();
    let postCount = 0;
    vi.stubGlobal("fetch", () => {
      postCount += 1;
      return deferred.promise;
    });
    setCsrfToken(CSRF);

    const first = logout();
    const second = logout();
    deferred.resolve(new Response(null, { status: 204 }));
    expect(await Promise.all([first, second])).toEqual([
      { ok: true, data: undefined },
      { ok: true, data: undefined },
    ]);
    expect(postCount).toBe(1);
    expect(assigned).toEqual(["/portal/login"]);
  });
});
