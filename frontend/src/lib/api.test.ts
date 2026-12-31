import * as v from "valibot";
import { describe, expect, it, vi } from "vitest";
import { json, stubFetch } from "../test-support/http.ts";
import { onGroupRevalidationRequired, requestJson, requestVoid, setCsrfToken } from "./api.ts";
import { isSessionInvalidError } from "./auth.ts";
import { PROTOCOL_VERSION, PROTOCOL_VERSION_HEADER } from "./protocol.ts";
import { WIRE_MAX_BYTES } from "./wire-json.ts";

const Body = v.object({ n: v.number() });

/** A response whose body is pulled only on demand, recording how far it was read. */
function lazyResponse(pull: (controller: ReadableStreamDefaultController<Uint8Array>) => void, headers: HeadersInit = {}) {
  const seen = { pulls: 0, cancelled: false };
  const body = new ReadableStream<Uint8Array>(
    {
      pull(controller) {
        seen.pulls += 1;
        pull(controller);
      },
      cancel() {
        seen.cancelled = true;
      },
    },
    { highWaterMark: 0 },
  );
  return { seen, response: new Response(body, { headers }) };
}

describe("response size cap", () => {
  it("refuses a declared oversize length without reading the body", async () => {
    const { seen, response } = lazyResponse(() => undefined, { "content-length": String(WIRE_MAX_BYTES + 1) });
    stubFetch({ "GET /big": () => response });
    expect(await requestJson(Body, "/big")).toEqual({ ok: false, error: { kind: "too_large" } });
    expect(seen).toEqual({ pulls: 0, cancelled: true });
  });

  it("cancels an undeclared streamed body as soon as it passes the cap", async () => {
    const chunk = new Uint8Array(1024 * 1024);
    const { seen, response } = lazyResponse((controller) => controller.enqueue(chunk));
    stubFetch({ "GET /endless": () => response });
    expect(await requestJson(Body, "/endless")).toEqual({ ok: false, error: { kind: "too_large" } });
    expect(seen).toEqual({ pulls: WIRE_MAX_BYTES / chunk.byteLength + 1, cancelled: true });
  });
});

describe("response body outcomes", () => {
  it.each([
    ["network", new TypeError("connection reset")],
    ["aborted", new DOMException("aborted", "AbortError")],
  ])("reports a body that fails after the headers as %s", async (kind, failure) => {
    stubFetch({ "GET /cut": () => lazyResponse((controller) => controller.error(failure)).response });
    expect(await requestJson(Body, "/cut")).toEqual({ ok: false, error: { kind } });
  });

  it("decodes a fitting body through the schema and reports a mismatch as a wire error", async () => {
    stubFetch({ "GET /good": { n: 1 }, "GET /bad": { n: "1" } });
    expect(await requestJson(Body, "/good")).toEqual({ ok: true, data: { n: 1 } });
    expect(await requestJson(Body, "/bad")).toMatchObject({ ok: false, error: { kind: "wire", error: { code: "schema", path: "$.n" } } });
  });

  it.each([
    ["a catalog code", json({ error: "head_advanced" }, 409), { status: 409, body: { error: "head_advanced" }, retry: "after_refresh" }],
    ["an unknown code", json({ error: "bad_gateway" }, 502), { status: 502, body: { error: "bad_gateway" }, retry: null }],
    ["an undecodable body", new Response("<html>", { status: 500 }), { status: 500, body: null, retry: null }],
    ["a duplicate-key body", new Response('{"error":"forbidden","error":"forbidden"}', { status: 403 }), { status: 403, body: null, retry: null }],
  ])("reports a non-2xx response with %s", async (_name, response, expected) => {
    stubFetch({ "GET /fail": () => response });
    expect(await requestJson(Body, "/fail")).toEqual({ ok: false, error: { kind: "http", ...expected } });
  });
});

describe("request headers", () => {
  it("sends the protocol version on same-origin requests and the CSRF token only on same-origin writes", async () => {
    const external = "https://login.microsoftonline.com/tenant/oauth2/v2.0/token";
    const { calls } = stubFetch();
    setCsrfToken("csrf-token");
    await requestJson(Body, "/portal/api/inbox");
    await requestVoid("/portal/api/logout");
    await requestVoid(external);
    expect(calls.map((call) => [call.url, call.headers.get(PROTOCOL_VERSION_HEADER), call.headers.get("x-symmetry-csrf")])).toEqual([
      ["/portal/api/inbox", PROTOCOL_VERSION, null],
      ["/portal/api/logout", PROTOCOL_VERSION, "csrf-token"],
      [external, null, null],
    ]);
  });
});

const flagged = () => json({ error: "group_revalidation_required" }, 403);

describe("group revalidation", () => {
  it("notifies subscribers once per same-origin 403 and marks the session invalid", async () => {
    stubFetch({ "GET /portal/api/inbox": flagged, "GET https://elsewhere.example/x": flagged });
    const listener = vi.fn<() => void>();
    const unsubscribe = onGroupRevalidationRequired(listener);

    const result = await requestJson(Body, "/portal/api/inbox");
    expect(!result.ok && isSessionInvalidError(result.error)).toBe(true);
    await requestJson(Body, "https://elsewhere.example/x");
    expect(listener).toHaveBeenCalledTimes(1);

    unsubscribe();
    await requestJson(Body, "/portal/api/inbox");
    expect(listener).toHaveBeenCalledTimes(1);
  });
});
